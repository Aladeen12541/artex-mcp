package setup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	sqlfiles "artex-mcp/deploy/sql"
	"artex-mcp/internal/artexapi"
	"artex-mcp/internal/artexdb"
	"artex-mcp/internal/config"
)

func apply(ctx context.Context, o Options, d deps) error {
	r, err := newRun(o, d, true)
	if err != nil {
		return err
	}
	if !o.AdminDSN.IsSet() {
		return errors.New("setup: apply needs the Postgres admin DSN")
	}
	if o.AdminUser == "" || !o.AdminPass.IsSet() {
		return errors.New("setup: apply needs an ARTEX account (user and password) to create the profiles")
	}
	if err := r.lock(); err != nil {
		return err
	}
	defer r.close()
	if err := r.loadManifest(); err != nil {
		return err
	}
	labels, err := r.labels(ctx)
	if err != nil {
		return err
	}
	db := d.db(o.AdminDSN)
	api, err := d.profiles(r.adminOptions())
	if err != nil {
		return err
	}
	defer api.Close(context.WithoutCancel(ctx))
	list, err := api.Profiles(ctx)
	if err != nil {
		return fmt.Errorf("setup: list ARTEX's profiles: %w", err)
	}
	items, err := r.plan(ctx, sources{db: db, profiles: list, listed: true}, labels)
	if err != nil {
		return err
	}
	r.printf("artex-mcp setup apply (state directory %s)\n", r.dir)
	if n := conflicts(items); n > 0 {
		r.printPlan(items)
		return fmt.Errorf("setup: %d conflict(s); nothing was changed", n)
	}

	sec, err := r.doEnv(items[0], o)
	if err != nil {
		return err
	}
	for _, it := range items[1:] {
		switch it.kind {
		case kindServiceUser:
			err = r.doUser(ctx, db, it, sec)
		case kindReadOnlyRole:
			err = r.doRole(ctx, db, it, sec)
		case kindProfile:
			err = r.doProfile(ctx, api, it, sec)
		case kindProfilesFile:
			err = r.doProfilesFile(it)
		}
		if err != nil {
			return err
		}
	}
	if len(labels) == 0 {
		r.printf("No agent labels: the tokens file has no principals. Add tokens, then apply again to add their profiles.\n")
	}
	r.printf("Setup is applied. Start (or restart) artex-mcp with %s as its env file, then run setup verify.\n", r.path(EnvFile))
	return nil
}

// doEnv writes the env file. Its checksum is recorded while the file holds
// only what setup wrote, so that rollback deletes it only then.
func (r *run) doEnv(it *item, o Options) (secrets, error) {
	st := it.step
	if it.verb == verbKeep {
		sec, _, err := r.readSecrets()
		if err != nil {
			return secrets{}, err
		}
		note := noteOf(it)
		if it.ours && st.SHA256 != it.sum {
			st.SHA256, note = it.sum, " (recorded its checksum)"
		}
		if st.State == statePending || note != noteOf(it) { // written, but not marked done; or a checksum to record
			if err := r.finish(st); err != nil {
				return secrets{}, err
			}
		}
		r.line("kept", it.what+note)
		return sec, nil
	}
	if st == nil {
		st = &step{Kind: kindEnvFile, Name: EnvFile}
	}
	if err := r.begin(st); err != nil {
		return secrets{}, err
	}
	fresh := it.sum == "" // no file when the plan looked
	sec, added, err := r.ensureSecrets(o.AdminDSN, fresh)
	if errors.Is(err, os.ErrExist) {
		if ferr := r.forget(st); ferr != nil {
			return secrets{}, ferr
		}
		return secrets{}, fmt.Errorf("setup: %s appeared while setup ran; it is not setup's, so setup stopped", r.path(EnvFile))
	}
	if err != nil {
		return secrets{}, err
	}
	if fresh || it.ours {
		data, err := os.ReadFile(r.path(EnvFile))
		if err != nil {
			return secrets{}, fmt.Errorf("setup: %w", err)
		}
		st.SHA256 = fileSum(data)
	}
	if err := r.finish(st); err != nil {
		return secrets{}, err
	}
	note := ""
	if !fresh && !it.ours {
		note = ": it changed since setup wrote it, so rollback will leave it"
	}
	r.line(done(it.verb), fmt.Sprintf("%s (generated %s)%s", it.what, strings.Join(added, ", "), note))
	return sec, nil
}

// doUser creates the service user and records its id: rollback deletes only
// the user with that id and name.
func (r *run) doUser(ctx context.Context, db database, it *item, sec secrets) error {
	switch {
	case it.verb == verbKeep && it.adoptID != 0: // a manifest that records no id
		it.step.ID = it.adoptID
		r.line("kept", it.what+" (recorded its id)")
		return r.finish(it.step)
	case it.verb == verbKeep:
		r.line("kept", it.what+noteOf(it))
		return nil
	case it.verb == verbAdopt:
		it.step.ID = it.adoptID
		r.line("kept", it.what)
		return r.finish(it.step)
	}
	st := it.step
	if st == nil {
		st = &step{Kind: kindServiceUser, Name: r.cfg.Artex.Username}
	}
	st.ID = 0
	if err := r.begin(st); err != nil {
		return err
	}
	id, err := db.CreateUser(ctx, r.cfg.Artex.Username, sec.servicePassword)
	if errors.Is(err, artexdb.ErrUserExists) {
		// Someone else created it since the plan looked: it is not ours.
		if ferr := r.forget(st); ferr != nil {
			return ferr
		}
		return fmt.Errorf("setup: an ARTEX user named %q appeared while setup ran; it is not setup's, so setup stopped", r.cfg.Artex.Username)
	}
	if err != nil {
		return fmt.Errorf("setup: create the service user: %w", err)
	}
	st.ID = id
	if err := r.finish(st); err != nil {
		return err
	}
	r.line(done(it.verb), it.what)
	return nil
}

// doRole applies the read-only role and records its OID: apply updates and
// rollback drops only the role with that OID.
func (r *run) doRole(ctx context.Context, db database, it *item, sec secrets) error {
	if it.verb == verbKeep {
		r.line("kept", it.what+noteOf(it))
		return nil
	}
	st := it.step
	if st == nil {
		st = &step{Kind: kindReadOnlyRole, Name: sqlfiles.ReadOnlyRole}
	}
	note := ""
	switch {
	case it.verb != verbUpdate: // create or recreate: a new role
		st.OID = 0
	case it.adoptOID != 0: // a manifest that records no OID: the login proved it
		st.OID, note = it.adoptOID, " (recorded its OID)"
	}
	if err := r.begin(st); err != nil {
		return err
	}
	oid, err := db.ApplyRole(ctx, st.OID, sec.roPassword)
	switch {
	case errors.Is(err, artexdb.ErrRoleChanged) && st.OID == 0:
		// Someone else created it since the plan looked: it is not ours.
		if ferr := r.forget(st); ferr != nil {
			return ferr
		}
		return fmt.Errorf("setup: a role named %s appeared while setup ran; it is not setup's, so setup stopped", sqlfiles.ReadOnlyRole)
	case errors.Is(err, artexdb.ErrRoleChanged):
		return fmt.Errorf("setup: the read-only role is no longer the one setup created (OID %d): it was dropped or replaced "+
			"while setup ran, so setup stopped; run setup apply again", st.OID)
	case err != nil:
		return fmt.Errorf("setup: apply the read-only role: %w", err)
	}
	if st.OID == 0 {
		st.OID = oid
	}
	if err := r.finish(st); err != nil {
		return err
	}
	r.line(done(it.verb), it.what+note)
	return nil
}

func (r *run) doProfile(ctx context.Context, api profileAPI, it *item, sec secrets) error {
	switch it.verb {
	case verbKeep:
		r.line("kept", it.what+noteOf(it))
		return nil
	case verbAdopt:
		it.step.ID = it.adoptID
		if err := r.finish(it.step); err != nil {
			return err
		}
		r.line("kept", it.what+noteOf(it))
		return nil
	}
	st := it.step
	if st == nil {
		st = &step{Kind: kindProfile, Label: it.label, Model: it.model}
	}
	st.Name, st.BaseURL, st.ID = it.name, r.baseURL, 0
	if err := r.begin(st); err != nil {
		return err
	}
	id, err := api.CreateProfile(ctx, artexapi.ProfileSpec{
		Name:             it.name,
		BaseURL:          r.baseURL,
		Model:            it.model,
		APIKey:           sec.modelPortKey,
		SessionHeaderKey: sessionHeader,
		// Agent profiles stay out of ARTEX's failover pool: a failover must
		// never hand another task's turns to an agent (and its grants).
		PoolExclude: true,
	})
	// Rollback compares what ARTEX lists with these settings
	// (profileChanges): keep the two in step.
	if err != nil {
		return r.profileError(it, err)
	}
	st.ID = id
	if err := r.finish(st); err != nil {
		return err
	}
	r.line(done(it.verb), fmt.Sprintf("ARTEX profile #%d %q: model %s at %s", id, it.name, it.model, r.baseURL))
	return nil
}

// The settings every profile is created with besides its name, model, base
// URL and key: what artexapi.CreateProfile sends, as ARTEX lists them back.
const (
	profileFormat       = "openai"
	sessionHeaderMode   = "custom"
	sessionRecoveryMode = "off"
	promptCacheKeyMode  = "off"
)

// profileChanges lists how p differs from what setup created it with: the
// recorded name, model and base URL, the fixed settings, and the key (through
// ARTEX's hint of it, when key is set). It shows no value that may be secret:
// neither the base URL nor the key hint.
func profileChanges(s *step, p artexapi.Profile, key config.Secret) []string {
	var changes []string
	add := func(changed bool, format string, args ...any) {
		if changed {
			changes = append(changes, fmt.Sprintf(format, args...))
		}
	}
	add(p.Name != s.Name, "renamed to %q", p.Name)
	add(p.Model != s.Model, "model is now %s", p.Model)
	add(p.BaseURL != s.BaseURL, "base URL changed")
	add(p.Format != profileFormat, "format is now %s", p.Format)
	add(!p.Streaming, "streaming is off")
	add(!p.PoolExclude, "it is in ARTEX's failover pool")
	add(p.SessionHeaderKey != sessionHeader || p.SessionHeaderMode != sessionHeaderMode, "session header changed")
	add(p.SessionRecoveryMode != sessionRecoveryMode, "session recovery is now %s", p.SessionRecoveryMode)
	add(p.PromptCacheKeyMode != promptCacheKeyMode, "prompt cache key is now %s", p.PromptCacheKeyMode)
	if hint := keyHint(key); hint != "" {
		add(p.APIKeyHint != hint, "API key changed")
	}
	return changes
}

// keyHint is ARTEX's hint of a profile key: "…" and its last four
// characters; "" when the key is unknown.
func keyHint(key config.Secret) string {
	k := key.Value()
	if len(k) <= 4 {
		return ""
	}
	return "…" + k[len(k)-4:]
}

// profileError explains ARTEX refusing a profile. ARTEX checks the base URL
// before it saves a profile: the host must resolve, and a private address is
// allowed only for a host:port listed in ARTEX_LLM_PRIVATE_ENDPOINTS.
func (r *run) profileError(it *item, err error) error {
	reason := ""
	var ae *artexapi.Error
	if errors.As(err, &ae) && ae.Reason != "" {
		reason = " (ARTEX: " + ae.Reason + ")"
	}
	if artexapi.StatusOf(err) == 400 {
		return fmt.Errorf("setup: ARTEX refused profile %q%s: it must resolve the model port's host, and it accepts a private "+
			"address only for a host:port listed in ARTEX_LLM_PRIVATE_ENDPOINTS. Start artex-mcp with %s as its env file, "+
			"check that the ARTEX panel has ARTEX_LLM_PRIVATE_ENDPOINTS=%s, then run setup apply again; the steps done so far are kept (%w)",
			it.name, reason, r.path(EnvFile), r.privateEndpoint(), err)
	}
	return fmt.Errorf("setup: create profile %q%s: %w", it.name, reason, err)
}

// profileEntry is one line of profiles.json.
type profileEntry struct {
	ID    int64  `json:"id"`
	Name  string `json:"name"`
	Model string `json:"model"`
	Label string `json:"label,omitempty"` // agent label; empty for the upstream profile
}

// profilesDoc is profiles.json: the profiles setup created, for operators and
// tools. artex-mcp itself recognises agent profiles by their model.
type profilesDoc struct {
	Version  int            `json:"version"`
	Profiles []profileEntry `json:"profiles"`
}

func (r *run) profileEntries() []profileEntry {
	entries := []profileEntry{}
	for _, s := range r.m.Steps {
		if s.Kind == kindProfile && s.State == stateDone {
			entries = append(entries, profileEntry{ID: s.ID, Name: s.Name, Model: s.Model, Label: s.Label})
		}
	}
	return entries
}

// profilesFileContent is profiles.json as setup writes it for the profiles
// the manifest records.
func (r *run) profilesFileContent() ([]byte, error) {
	entries := []profileEntry{}
	if r.m != nil {
		entries = r.profileEntries()
	}
	data, err := json.MarshalIndent(profilesDoc{Version: 1, Profiles: entries}, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

// doProfilesFile writes profiles.json: a new file without ever replacing
// one, or anew over the file the plan found to be setup's. It records the
// checksum, so that rollback deletes the file only while it is unchanged.
func (r *run) doProfilesFile(it *item) error {
	st := it.step
	if st == nil {
		st = &step{Kind: kindProfilesFile, Name: ProfilesFile}
	}
	if err := r.begin(st); err != nil {
		return err
	}
	data, err := r.profilesFileContent()
	if err != nil {
		return err
	}
	path := r.path(ProfilesFile)
	if it.sum == "" { // no file when the plan looked
		err = createFileAtomic(path, data)
		if errors.Is(err, os.ErrExist) {
			if ferr := r.forget(st); ferr != nil {
				return ferr
			}
			return fmt.Errorf("setup: %s appeared while setup ran; it is not setup's, so setup stopped", path)
		}
	} else {
		err = writeFileAtomic(path, data)
	}
	if err != nil {
		return fmt.Errorf("setup: write %s: %w", path, err)
	}
	st.SHA256 = fileSum(data)
	if err := r.finish(st); err != nil {
		return err
	}
	r.line("wrote", fmt.Sprintf("%s (%d profiles)", it.what, len(r.profileEntries())))
	return nil
}

// done is a verb's past tense for progress lines.
func done(verb string) string {
	switch verb {
	case verbCreate:
		return "created"
	case verbRecreate:
		return "recreated"
	case verbUpdate:
		return "updated"
	}
	return verb
}

func noteOf(it *item) string {
	if it.why == "" {
		return ""
	}
	return ": " + it.why
}
