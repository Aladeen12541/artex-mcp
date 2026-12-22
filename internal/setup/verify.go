package setup

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"

	"artex-mcp/internal/artexapi"
	"artex-mcp/internal/core"
)

// checker counts and prints verify's checks.
type checker struct {
	r             *run
	total, failed int
}

func (c *checker) ok(what, detail string) {
	c.total++
	c.r.line("ok", what+": "+detail)
}

func (c *checker) fail(what, detail string) {
	c.total++
	c.failed++
	c.r.line("FAIL", what+": "+detail)
}

func (c *checker) result() error {
	if c.failed > 0 {
		return fmt.Errorf("setup: verify: %d of %d checks failed", c.failed, c.total)
	}
	c.r.printf("All %d checks passed.\n", c.total)
	return nil
}

func verify(ctx context.Context, o Options, d deps) error {
	r, err := newRun(o, d, false)
	if err != nil {
		return err
	}
	if err := r.loadManifest(); err != nil {
		return err
	}
	c := &checker{r: r}
	r.printf("artex-mcp setup verify (state directory %s)\n", r.dir)
	if r.m == nil {
		c.fail("manifest", "none: run setup apply")
		return c.result()
	}
	for _, s := range r.m.Steps {
		if s.State == statePending {
			c.fail(s.Kind+" "+s.Name, "did not finish: run setup apply")
		}
	}

	sec, missing, err := r.readSecrets()
	switch {
	case err != nil:
		c.fail("env file", err.Error())
	case len(missing) > 0:
		c.fail("env file", r.path(EnvFile)+" lacks "+strings.Join(missing, ", "))
	default:
		c.ok("env file", fmt.Sprintf("%s, mode 0600, with %s", r.path(EnvFile), strings.Join(r.secretVars(), ", ")))
	}

	user := r.cfg.Artex.Username
	svc := artexapi.Options{BaseURL: r.cfg.Artex.URL, Username: user, Password: sec.servicePassword}
	loggedIn := false
	switch {
	case !sec.servicePassword.IsSet():
		c.fail("service user "+user, "no password in the env file")
	default:
		models, err := d.serviceModels(ctx, svc)
		if err != nil {
			c.fail("service user "+user, "cannot log in to ARTEX and list profiles: "+err.Error())
		} else {
			loggedIn = true
			c.ok("service user "+user, fmt.Sprintf("logs in to ARTEX at %s and lists %d profiles", r.cfg.Artex.URL, len(models)))
		}
	}

	if r.cfg.Artex.RODSNEnv != "" {
		what := "read-only role"
		switch {
		case !sec.roDSN.IsSet():
			c.fail(what, "no "+r.cfg.Artex.RODSNEnv+" in the env file")
		default:
			if err := d.checkReadOnly(ctx, sec.roDSN); err != nil {
				c.fail(what, err.Error())
			} else {
				c.ok(what, "the brain_ro views are readable; ARTEX's tables are not; writes are refused")
			}
		}
	}

	r.verifyProfiles(ctx, c, svc, sec, loggedIn)
	r.verifyProfilesFile(c)
	return c.result()
}

func (r *run) verifyProfiles(ctx context.Context, c *checker, svc artexapi.Options, sec secrets, loggedIn bool) {
	labels, err := r.labels(ctx)
	if err != nil {
		c.fail("agent labels", err.Error())
	}
	want := []string{core.RouteUpstream}
	for _, l := range labels {
		want = append(want, core.RouteAgentPrefix+l)
	}
	for _, model := range want {
		if r.findProfile(model) == nil {
			c.fail("profile for model "+model, "none recorded: run setup apply")
		}
	}
	var steps []*step
	for _, s := range r.m.Steps {
		if s.Kind == kindProfile && s.State == stateDone {
			steps = append(steps, s)
		}
	}
	if len(steps) == 0 {
		return
	}
	if !loggedIn {
		c.fail("profiles", "not checked: the service user cannot log in")
		return
	}
	// Any ARTEX user may list profiles: the service account does, so verify
	// needs no admin credentials.
	api, err := r.d.profiles(svc)
	if err != nil {
		c.fail("profiles", err.Error())
		return
	}
	defer api.Close(context.WithoutCancel(ctx))
	list, err := api.Profiles(ctx)
	if err != nil {
		c.fail("profiles", "cannot list ARTEX's profiles: "+err.Error())
		return
	}
	hint := keyHint(sec.modelPortKey)
	for _, s := range steps {
		what := fmt.Sprintf("profile #%d %q", s.ID, s.Name)
		i := slices.IndexFunc(list, func(p artexapi.Profile) bool { return int64(p.ID) == s.ID })
		if i < 0 {
			c.fail(what, "missing in ARTEX: run setup apply")
			continue
		}
		p := list[i]
		var bad []string
		check := func(ok bool, format string, args ...any) {
			if !ok {
				bad = append(bad, fmt.Sprintf(format, args...))
			}
		}
		check(p.Model == s.Model, "model is %s, want %s", p.Model, s.Model)
		check(p.BaseURL == r.baseURL, "base URL is %s, want %s", p.BaseURL, r.baseURL)
		check(p.Format == "openai", "format is %s, want openai", p.Format)
		check(p.SessionHeaderKey == sessionHeader && p.SessionHeaderMode == "custom",
			"session header is %q (mode %s), want %s (custom)", p.SessionHeaderKey, p.SessionHeaderMode, sessionHeader)
		check(p.PoolExclude, "it is in ARTEX's failover pool")
		check(hint != "" && p.APIKeyHint == hint, "its key is not the model-port key in the env file")
		if len(bad) > 0 {
			c.fail(what, strings.Join(bad, "; ")+" (run setup rollback, then setup apply, to recreate it)")
		} else {
			c.ok(what, fmt.Sprintf("model %s at %s, header %s, model-port key", s.Model, r.baseURL, sessionHeader))
		}
	}
}

func (r *run) verifyProfilesFile(c *checker) {
	path := r.path(ProfilesFile)
	data, err := os.ReadFile(path)
	if err != nil {
		c.fail("profiles file", err.Error())
		return
	}
	var doc profilesDoc
	if err := json.Unmarshal(data, &doc); err != nil {
		c.fail("profiles file", path+" does not parse")
		return
	}
	if !slices.Equal(doc.Profiles, r.profileEntries()) {
		c.fail("profiles file", path+" does not match the manifest: run setup apply")
		return
	}
	c.ok("profiles file", fmt.Sprintf("%s lists %d profiles", path, len(doc.Profiles)))
}
