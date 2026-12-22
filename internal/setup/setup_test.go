package setup

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"artex-mcp/internal/artexapi"
	"artex-mcp/internal/auth"
	"artex-mcp/internal/config"
)

func TestApplyFreshInstall(t *testing.T) {
	h := newHarness(t)
	if err := h.apply("claude-code", "codex"); err != nil {
		t.Fatalf("apply: %v\n%s", err, h.out.String())
	}
	out := h.out.String()
	h.noSecretsIn(out)

	if m := fileMode(t, h.dir); m != 0o700 {
		t.Errorf("state directory mode %04o", m)
	}
	for _, f := range []string{EnvFile, ManifestFile, ProfilesFile} {
		if m := fileMode(t, filepath.Join(h.dir, f)); m != 0o600 {
			t.Errorf("%s mode %04o", f, m)
		}
	}
	env := h.env()
	pw, key, ro := env["ARTEX_MCP_PASSWORD"], env["MODEL_PORT_KEY"], env["ARTEX_MCP_RO_DSN"]
	if len(pw) != 48 || len(key) != 64 || !strings.HasPrefix(ro, "postgres://artex_brain_ro:") ||
		!strings.Contains(ro, "@postgres:5432/artex?sslmode=disable") {
		t.Fatalf("env file: password %d chars, key %d chars, read-only DSN shape %q", len(pw), len(key), strings.SplitN(ro, ":", 2)[0])
	}
	if h.db.users["artex-mcp"] != pw {
		t.Error("the service user does not have the env file's password")
	}
	if !h.db.role || !strings.Contains(ro, ":"+h.db.rolePW+"@") {
		t.Error("the read-only role does not have the env file's password")
	}

	want := []struct{ name, model string }{
		{"Claude Code (MCP)", "agent:claude-code"},
		{"Codex (MCP)", "agent:codex"},
		{"DeepSeek (via MCP)", "upstream"},
	}
	if len(h.artex.profiles) != len(want) {
		t.Fatalf("profiles: %+v", h.artex.profiles)
	}
	for i, w := range want {
		p := h.artex.profiles[i]
		if p.Name != w.name || p.Model != w.model || p.BaseURL != DefaultModelBaseURL || !p.PoolExclude ||
			p.SessionHeaderKey != "X-Artex-Session" || p.SessionHeaderMode != "custom" || h.artex.keys[int64(p.ID)] != key {
			t.Errorf("profile %d = %+v", i, p)
		}
	}

	m := h.manifest()
	var kinds []string
	for _, s := range m.Steps {
		if s.State != stateDone {
			t.Errorf("step %s %s is %s", s.Kind, s.Name, s.State)
		}
		kinds = append(kinds, s.Kind)
	}
	wantKinds := []string{kindEnvFile, kindServiceUser, kindReadOnlyRole, kindProfile, kindProfile, kindProfile, kindProfilesFile}
	if !slices.Equal(kinds, wantKinds) {
		t.Errorf("manifest steps %v, want %v", kinds, wantKinds)
	}

	data, err := os.ReadFile(filepath.Join(h.dir, ProfilesFile))
	if err != nil {
		t.Fatal(err)
	}
	var doc profilesDoc
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Profiles) != 3 || doc.Profiles[0].Label != "claude-code" || doc.Profiles[2].Label != "" || doc.Profiles[2].Model != "upstream" {
		t.Errorf("profiles.json = %+v", doc)
	}
	if h.artex.open != 0 {
		t.Errorf("%d ARTEX sessions left open", h.artex.open)
	}
	if err := h.verify("claude-code", "codex"); err != nil {
		t.Fatalf("verify after apply: %v\n%s", err, h.out.String())
	}
	h.noSecretsIn(h.out.String())
}

func TestApplyIsIdempotent(t *testing.T) {
	h := newHarness(t)
	if err := h.apply("hermes"); err != nil {
		t.Fatal(err)
	}
	envBefore, _ := os.ReadFile(filepath.Join(h.dir, EnvFile))
	stepsBefore := len(h.manifest().Steps)
	callsBefore := len(h.artex.calls)

	if err := h.apply("hermes"); err != nil {
		t.Fatalf("second apply: %v\n%s", err, h.out.String())
	}
	envAfter, _ := os.ReadFile(filepath.Join(h.dir, EnvFile))
	if string(envBefore) != string(envAfter) {
		t.Error("the second apply rewrote the env file")
	}
	if n := len(h.manifest().Steps); n != stepsBefore {
		t.Errorf("steps %d → %d", stepsBefore, n)
	}
	if len(h.artex.calls) != callsBefore || len(h.artex.profiles) != 2 {
		t.Errorf("the second apply changed ARTEX: %v", h.artex.calls[callsBefore:])
	}
	if got := strings.Count(strings.Join(h.db.calls, ","), "create-user"); got != 1 {
		t.Errorf("create-user ran %d times", got)
	}
	if !strings.Contains(h.out.String(), "kept      ARTEX profile") || !strings.Contains(h.out.String(), "updated   read-only role") {
		t.Errorf("second apply output:\n%s", h.out.String())
	}

	// A new label adds its profile and keeps the rest.
	if err := h.apply("hermes", "codex"); err != nil {
		t.Fatal(err)
	}
	if len(h.artex.profiles) != 3 || h.artex.byName("Codex (MCP)") == nil {
		t.Errorf("profiles after adding a label: %+v", h.artex.profiles)
	}
}

func TestApplyRefusesForeignResources(t *testing.T) {
	cases := []struct {
		name    string
		prepare func(h *harness)
		want    string
	}{
		{"user", func(h *harness) { h.db.users["artex-mcp"] = "someone-elses-password" }, "ARTEX user artex-mcp: an ARTEX user with this name exists"},
		{"role", func(h *harness) { h.db.role = true }, "read-only role artex_brain_ro and the brain_ro views: the role exists"},
		{"profile name", func(h *harness) { h.artex.add(artexapi.Profile{Name: "Codex (MCP)", Model: "gpt-5"}) }, "has this name and was not created by setup"},
		{"env file", func(h *harness) {
			if err := os.MkdirAll(h.dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(h.dir, EnvFile), []byte("X=1\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}, "exists and was not written by setup"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			tc.prepare(h)
			users, role, profiles := len(h.db.users), h.db.role, len(h.artex.profiles)
			err := h.apply("codex")
			if err == nil || !strings.Contains(err.Error(), "nothing was changed") {
				t.Fatalf("apply = %v", err)
			}
			if !strings.Contains(h.out.String(), tc.want) || !strings.Contains(h.out.String(), "CONFLICT") {
				t.Errorf("output does not explain the conflict (%q):\n%s", tc.want, h.out.String())
			}
			if len(h.db.users) != users || h.db.role != role || len(h.artex.profiles) != profiles || len(h.db.calls) != 0 {
				t.Errorf("a refused apply changed something: db calls %v, ARTEX calls %v", h.db.calls, h.artex.calls)
			}
			if _, err := os.Stat(filepath.Join(h.dir, ManifestFile)); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("a refused apply wrote a manifest: %v", err)
			}
		})
	}
}

// ARTEX refuses the profiles until it can resolve and reach the model port;
// the second apply, once artex-mcp runs, finishes the job.
func TestApplyResumesAfterProfileRefusal(t *testing.T) {
	h := newHarness(t)
	h.artex.refuse = &artexapi.Error{Method: "POST", Route: "/api/llm/profiles", Status: 400, Reason: "failed to resolve endpoint host"}
	err := h.apply("claude-code")
	if err == nil || !strings.Contains(err.Error(), "ARTEX_LLM_PRIVATE_ENDPOINTS=artex-mcp:8790") ||
		!strings.Contains(err.Error(), "failed to resolve endpoint host") || !strings.Contains(err.Error(), "run setup apply again") {
		t.Fatalf("apply = %v", err)
	}
	m := h.manifest()
	if s := m.Steps[len(m.Steps)-1]; s.Kind != kindProfile || s.State != statePending {
		t.Fatalf("last step = %+v, want a pending profile", s)
	}
	pw := h.env()["ARTEX_MCP_PASSWORD"]

	h.artex.refuse = nil
	if err := h.apply("claude-code"); err != nil {
		t.Fatalf("second apply: %v\n%s", err, h.out.String())
	}
	if h.env()["ARTEX_MCP_PASSWORD"] != pw || len(h.db.users) != 1 || len(h.artex.profiles) != 2 {
		t.Errorf("second apply: users %d, profiles %+v", len(h.db.users), h.artex.profiles)
	}
	if err := h.verify("claude-code"); err != nil {
		t.Fatalf("verify: %v\n%s", err, h.out.String())
	}
}

// A profile ARTEX created although setup never heard back is adopted, not
// created twice.
func TestApplyAdoptsProfileCreatedWithoutAnswer(t *testing.T) {
	h := newHarness(t)
	h.artex.lostAnswer = true
	if err := h.apply("codex"); err == nil {
		t.Fatal("apply succeeded although ARTEX's answer was lost")
	}
	if err := h.apply("codex"); err != nil {
		t.Fatalf("second apply: %v\n%s", err, h.out.String())
	}
	if len(h.artex.profiles) != 2 {
		t.Fatalf("profiles: %+v", h.artex.profiles)
	}
	p := h.artex.byName("Codex (MCP)")
	if s := h.manifest().Steps[3]; s.Kind != kindProfile || s.ID != int64(p.ID) || s.State != stateDone {
		t.Errorf("profile step %+v, ARTEX id %d", s, p.ID)
	}
}

// A failed user insert that took effect anyway is recognised by its password.
func TestApplyAdoptsUserCreatedWithoutAnswer(t *testing.T) {
	h := newHarness(t)
	h.db.createErr, h.db.createdAnyway = errors.New("connection reset"), true
	if err := h.apply("codex"); err == nil {
		t.Fatal("apply succeeded although the insert failed")
	}
	if s := h.manifest().Steps[1]; s.Kind != kindServiceUser || s.State != statePending {
		t.Fatalf("user step %+v", s)
	}
	if err := h.apply("codex"); err != nil {
		t.Fatalf("second apply: %v\n%s", err, h.out.String())
	}
	if s := h.manifest().Steps[1]; s.State != stateDone {
		t.Errorf("user step %+v", s)
	}
}

func TestRollbackRemovesOnlyWhatSetupCreated(t *testing.T) {
	h := newHarness(t)
	if err := h.apply("claude-code", "codex"); err != nil {
		t.Fatal(err)
	}
	foreign := h.artex.add(artexapi.Profile{Name: "Operator's own", Model: "agent:codex", BaseURL: DefaultModelBaseURL})
	h.db.users["alice"] = "alice-password-123"
	h.artex.calls, h.db.calls = nil, nil

	if err := h.rollback(); err != nil {
		t.Fatalf("rollback: %v\n%s", err, h.out.String())
	}
	h.noSecretsIn(h.out.String())
	if len(h.artex.profiles) != 1 || int64(h.artex.profiles[0].ID) != foreign {
		t.Errorf("profiles left: %+v", h.artex.profiles)
	}
	if _, ok := h.db.users["alice"]; !ok || len(h.db.users) != 1 || h.db.role {
		t.Errorf("users %v, role %v", h.db.users, h.db.role)
	}
	// Reverse order: profiles (last created first), then the role, then the user.
	wantARTEX := []string{"delete-profile 103", "delete-profile 102", "delete-profile 101"}
	if !slices.Equal(h.artex.calls, wantARTEX) {
		t.Errorf("ARTEX calls %v, want %v", h.artex.calls, wantARTEX)
	}
	if want := []string{"drop-role 16384", "delete-user 1 artex-mcp"}; !slices.Equal(h.db.calls, want) {
		t.Errorf("db calls %v, want %v", h.db.calls, want)
	}
	entries, _ := os.ReadDir(h.dir)
	for _, e := range entries {
		if e.Name() != lockFile {
			t.Errorf("left in the state directory: %s", e.Name())
		}
	}

	// Rolling back again is a no-op; applying again starts afresh.
	if err := h.rollback(); err != nil || !strings.Contains(h.out.String(), "Nothing to roll back") {
		t.Fatalf("second rollback: %v\n%s", err, h.out.String())
	}
	if err := h.apply("codex"); err != nil {
		t.Fatalf("apply after rollback: %v\n%s", err, h.out.String())
	}
	if err := h.verify("codex"); err != nil {
		t.Fatalf("verify: %v\n%s", err, h.out.String())
	}
}

func TestRollbackLeavesChangedProfiles(t *testing.T) {
	h := newHarness(t)
	if err := h.apply("codex"); err != nil {
		t.Fatal(err)
	}
	id := int64(h.artex.byName("Codex (MCP)").ID)
	h.artex.edit(id, func(p *artexapi.Profile) { p.Model = "gpt-5"; p.BaseURL = "https://api.example.com/v1" })
	if err := h.rollback(); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if h.artex.byName("Codex (MCP)") == nil || !strings.Contains(h.out.String(), "changed in ARTEX since setup created it") {
		t.Errorf("a changed profile was deleted, or not reported:\n%s", h.out.String())
	}
	if h.artex.byName("DeepSeek (via MCP)") != nil {
		t.Error("the unchanged profile was not deleted")
	}
}

func TestRollbackStopsOnActiveProfile(t *testing.T) {
	h := newHarness(t)
	if err := h.apply("codex"); err != nil {
		t.Fatal(err)
	}
	h.artex.active = int64(h.artex.byName("Codex (MCP)").ID)
	err := h.rollback()
	if err == nil || !strings.Contains(err.Error(), "Activate another profile in ARTEX") {
		t.Fatalf("rollback = %v", err)
	}
	if !h.db.role || len(h.db.users) != 1 {
		t.Error("rollback went on past the profile it could not delete")
	}
	h.artex.active = 0
	if err := h.rollback(); err != nil {
		t.Fatalf("rollback after the fix: %v\n%s", err, h.out.String())
	}
	if len(h.artex.profiles) != 0 || h.db.role || len(h.db.users) != 0 {
		t.Errorf("left: profiles %+v, role %v, users %v", h.artex.profiles, h.db.role, h.db.users)
	}
}

// A pending user step whose user has another password was not setup's
// doing: rollback leaves the user, says so, and hands it back.
func TestRollbackPendingUserNeedsProof(t *testing.T) {
	h := newHarness(t)
	h.db.createErr = errors.New("connection reset") // the insert did not happen
	if err := h.apply("codex"); err == nil {
		t.Fatal("apply succeeded")
	}
	h.db.users["artex-mcp"] = "created-by-someone-else"
	res, err := h.rollbackResult()
	if err != nil {
		t.Fatalf("rollback = %v\n%s", err, h.out.String())
	}
	if _, ok := h.db.users["artex-mcp"]; !ok {
		t.Error("rollback deleted a user it could not prove it created")
	}
	if len(res.Kept) != 1 || res.Kept[0].Kind != kindServiceUser || !strings.Contains(res.Kept[0].Reason, "cannot tell that it created it") ||
		!strings.Contains(h.out.String(), "left      ARTEX user artex-mcp: it exists, but its password is not the one setup generated") {
		t.Errorf("kept %+v\n%s", res.Kept, h.out.String())
	}
}

func TestRollbackNeedsCredentials(t *testing.T) {
	h := newHarness(t)
	if err := h.apply("codex"); err != nil {
		t.Fatal(err)
	}
	o := h.opts()
	o.AdminDSN = config.Secret{}
	if _, err := rollback(context.Background(), o, h.deps()); err == nil || !strings.Contains(err.Error(), "admin DSN") {
		t.Errorf("rollback without the DSN = %v", err)
	}
	o = h.opts()
	o.AdminPass = config.Secret{}
	if _, err := rollback(context.Background(), o, h.deps()); err == nil || !strings.Contains(err.Error(), "ARTEX account") {
		t.Errorf("rollback without the ARTEX account = %v", err)
	}
	if len(h.artex.profiles) != 2 || len(h.db.users) != 1 {
		t.Error("a refused rollback changed something")
	}
}

func TestPreviewChangesNothing(t *testing.T) {
	h := newHarness(t)
	o := h.opts("claude-code")
	o.AdminDSN, o.AdminPass = config.Secret{}, config.Secret{}
	if err := h.preview(o); err != nil {
		t.Fatalf("preview: %v\n%s", err, h.out.String())
	}
	out := h.out.String()
	for _, want := range []string{
		"create    env file", "unchecked ARTEX user artex-mcp: no admin DSN",
		`unchecked ARTEX profile "Claude Code (MCP)" (model agent:claude-code): no ARTEX admin account`,
		"ARTEX_LLM_PRIVATE_ENDPOINTS on the ARTEX panel must list artex-mcp:8790",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("preview output lacks %q:\n%s", want, out)
		}
	}
	if _, err := os.Stat(h.dir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("preview created the state directory: %v", err)
	}

	// With credentials it inspects, and reports conflicts as an error.
	h.db.users["artex-mcp"] = "x"
	err := h.preview(h.opts("claude-code"))
	if err == nil || !strings.Contains(h.out.String(), "CONFLICT  ARTEX user artex-mcp") {
		t.Fatalf("preview = %v\n%s", err, h.out.String())
	}
	if len(h.db.calls) != 0 || len(h.artex.calls) != 0 {
		t.Errorf("preview changed something: %v %v", h.db.calls, h.artex.calls)
	}
}

func TestVerifyFindsBreakage(t *testing.T) {
	cases := []struct {
		name    string
		breakIt func(h *harness)
		want    string
	}{
		{"profile deleted", func(h *harness) { h.artex.remove(int64(h.artex.byName("Codex (MCP)").ID)) }, "missing in ARTEX"},
		{"header changed", func(h *harness) {
			h.artex.edit(int64(h.artex.byName("Codex (MCP)").ID), func(p *artexapi.Profile) { p.SessionHeaderMode = "off" })
		}, "session header"},
		{"pool", func(h *harness) {
			h.artex.edit(int64(h.artex.byName("Codex (MCP)").ID), func(p *artexapi.Profile) { p.PoolExclude = false })
		}, "failover pool"},
		{"key changed", func(h *harness) {
			h.artex.edit(int64(h.artex.byName("Codex (MCP)").ID), func(p *artexapi.Profile) { p.APIKeyHint = "…zzzz" })
		}, "not the model-port key"},
		{"password changed", func(h *harness) { h.db.users["artex-mcp"] = "changed-in-artex-ui" }, "cannot log in"},
		{"role dropped", func(h *harness) { h.db.role = false }, "read-only login failed"},
		{"env file loose", func(h *harness) {
			if err := os.Chmod(filepath.Join(h.dir, EnvFile), 0o644); err != nil {
				t.Fatal(err)
			}
		}, "chmod 600"},
		{"profiles file", func(h *harness) {
			if err := os.Remove(filepath.Join(h.dir, ProfilesFile)); err != nil {
				t.Fatal(err)
			}
		}, "profiles file"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			if err := h.apply("codex"); err != nil {
				t.Fatal(err)
			}
			tc.breakIt(h)
			err := h.verify("codex")
			if err == nil || !strings.Contains(h.out.String(), "FAIL") || !strings.Contains(h.out.String(), tc.want) {
				t.Fatalf("verify = %v, want a FAIL about %q:\n%s", err, tc.want, h.out.String())
			}
		})
	}
	t.Run("label without a profile", func(t *testing.T) {
		h := newHarness(t)
		if err := h.apply("codex"); err != nil {
			t.Fatal(err)
		}
		if err := h.verify("codex", "hermes"); err == nil || !strings.Contains(h.out.String(), "profile for model agent:hermes: none recorded") {
			t.Fatalf("verify = %v\n%s", err, h.out.String())
		}
	})
	t.Run("nothing applied", func(t *testing.T) {
		h := newHarness(t)
		if err := h.verify("codex"); err == nil || !strings.Contains(h.out.String(), "manifest: none") {
			t.Fatalf("verify = %v\n%s", err, h.out.String())
		}
	})
}

// Without explicit labels, setup provisions every principal of the tokens
// file.
func TestLabelsFromTokensFile(t *testing.T) {
	h := newHarness(t)
	admin := auth.NewAdmin(h.cfg.TokensFile, nil)
	for _, l := range []string{"hermes", "claude-code"} {
		if _, err := admin.AddToken(l); err != nil {
			t.Fatal(err)
		}
	}
	if err := h.apply(); err != nil {
		t.Fatalf("apply: %v\n%s", err, h.out.String())
	}
	for _, name := range []string{"Claude Code (MCP)", "Hermes (MCP)", "DeepSeek (via MCP)"} {
		if h.artex.byName(name) == nil {
			t.Errorf("no profile %q: %+v", name, h.artex.profiles)
		}
	}
}

func TestProfileNames(t *testing.T) {
	for label, want := range map[string]string{
		"claude-code": "Claude Code (MCP)", "codex": "Codex (MCP)", "my.agent_2": "My Agent 2 (MCP)", "7up": "7up (MCP)",
	} {
		if got := profileName(label); got != want {
			t.Errorf("profileName(%q) = %q, want %q", label, got, want)
		}
	}
	if got := upstreamProfileName("deepseek-chat"); got != "DeepSeek (via MCP)" {
		t.Errorf("deepseek: %q", got)
	}
	if got := upstreamProfileName("gpt-5"); got != "Upstream (via MCP)" {
		t.Errorf("gpt-5: %q", got)
	}

	// Labels that read alike keep their raw names, so ARTEX's unique names hold.
	h := newHarness(t)
	h.cfg.Upstream.Model = "qwen3"
	if err := h.apply("claude-code", "claude_code"); err != nil {
		t.Fatalf("apply: %v\n%s", err, h.out.String())
	}
	for _, name := range []string{"claude-code (MCP)", "claude_code (MCP)", "Upstream (via MCP)"} {
		if h.artex.byName(name) == nil {
			t.Errorf("no profile %q: %+v", name, h.artex.profiles)
		}
	}
}

func TestReadOnlyDSN(t *testing.T) {
	cases := []struct{ admin, want string }{
		{"postgres://artex:pw@postgres:5432/artex?sslmode=disable", "postgres://artex_brain_ro:PW@postgres:5432/artex?sslmode=disable"},
		{"postgresql://artex:pw@db.example:6543/artexdb", "postgres://artex_brain_ro:PW@db.example:6543/artexdb"},
		{"host=postgres port=5432 user=artex password='a b' dbname=artex sslmode=require", "postgres://artex_brain_ro:PW@postgres:5432/artex?sslmode=require"},
		{"host=/var/run/postgresql user=artex dbname=artex", "postgres://artex_brain_ro:PW@/artex?host=%2Fvar%2Frun%2Fpostgresql&port=5432"},
	}
	for _, tc := range cases {
		got, err := readOnlyDSN(config.NewSecret(tc.admin), "PW")
		if err != nil || got != tc.want {
			t.Errorf("readOnlyDSN(%q) = %q, %v; want %q", tc.admin, got, err, tc.want)
		}
	}
	if _, err := readOnlyDSN(config.NewSecret("postgres://artex:Hunter2-secret@%zz"), "PW"); err == nil || strings.Contains(err.Error(), "Hunter2") {
		t.Errorf("a bad DSN: %v", err)
	}
}

func TestNoReadOnlyRoleWhenDisabled(t *testing.T) {
	h := newHarness(t)
	h.cfg.Artex.RODSNEnv = ""
	if err := h.apply("codex"); err != nil {
		t.Fatal(err)
	}
	if h.db.role || len(h.env()) != 2 || slices.ContainsFunc(h.manifest().Steps, func(s *step) bool { return s.Kind == kindReadOnlyRole }) {
		t.Errorf("role %v, env %d variables", h.db.role, len(h.env()))
	}
	if err := h.verify("codex"); err != nil {
		t.Fatalf("verify: %v\n%s", err, h.out.String())
	}
}

// A lost env file cannot be regenerated over resources that hold its secrets.
func TestLostEnvFileIsAConflict(t *testing.T) {
	h := newHarness(t)
	if err := h.apply("codex"); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(h.dir, EnvFile)); err != nil {
		t.Fatal(err)
	}
	err := h.apply("codex")
	if err == nil || !strings.Contains(h.out.String(), "its password is not in the env file") ||
		!strings.Contains(h.out.String(), "model-port key it holds is not in the env file") {
		t.Fatalf("apply = %v\n%s", err, h.out.String())
	}
	// Rollback does not need the lost secrets.
	if err := h.rollback(); err != nil {
		t.Fatalf("rollback: %v\n%s", err, h.out.String())
	}
	if err := h.apply("codex"); err != nil {
		t.Fatalf("apply after rollback: %v\n%s", err, h.out.String())
	}
}

func TestStateDirChecks(t *testing.T) {
	h := newHarness(t)
	if err := os.MkdirAll(h.dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(h.dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := h.apply("codex"); err == nil || !strings.Contains(err.Error(), "chmod 700") {
		t.Fatalf("apply in a 0755 state directory = %v", err)
	}
	o := h.opts()
	o.StateDir = ""
	if err := apply(context.Background(), o, h.deps()); err == nil {
		t.Error("apply without a state directory succeeded")
	}
	o = h.opts("Not A Label")
	if err := apply(context.Background(), o, h.deps()); err == nil {
		t.Error("apply with an invalid label succeeded")
	}
	o = h.opts()
	o.ModelBaseURL = "http://user:pw@artex-mcp:8790/v1"
	if err := apply(context.Background(), o, h.deps()); err == nil || strings.Contains(err.Error(), "pw") {
		t.Errorf("apply with credentials in the model base URL = %v", err)
	}
}

func TestLockRefusesConcurrentRuns(t *testing.T) {
	h := newHarness(t)
	r, err := newRun(h.opts(), h.deps(), true)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.lock(); err != nil {
		t.Fatal(err)
	}
	defer r.close()
	if err := h.apply("codex"); err == nil || !strings.Contains(err.Error(), "another setup run") {
		t.Fatalf("apply while locked = %v", err)
	}
}

func TestManifestRefusesForeignFileNames(t *testing.T) {
	h := newHarness(t)
	if err := os.MkdirAll(h.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	doc := `{"version":1,"artex_url":"x","steps":[{"kind":"env_file","name":"../../etc/passwd","state":"done","updated":"2026-12-21T00:00:00Z"}]}`
	if err := os.WriteFile(filepath.Join(h.dir, ManifestFile), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := h.rollback(); err == nil || !strings.Contains(err.Error(), "unexpected file") {
		t.Fatalf("rollback = %v", err)
	}
}

// The env file keeps lines setup did not write when a variable is added.
func TestEnvFileAddsMissingVariables(t *testing.T) {
	h := newHarness(t)
	h.cfg.Artex.RODSNEnv = ""
	if err := h.apply("codex"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(h.dir, EnvFile)
	data, _ := os.ReadFile(path)
	if err := os.WriteFile(path, append(data, "# note\n"...), 0o600); err != nil {
		t.Fatal(err)
	}
	h.cfg.Artex.RODSNEnv = "ARTEX_MCP_RO_DSN"
	if err := h.apply("codex"); err != nil {
		t.Fatalf("apply: %v\n%s", err, h.out.String())
	}
	after, _ := os.ReadFile(path)
	if !strings.HasPrefix(string(after), string(data)+"# note\n") || !strings.Contains(string(after), "\nARTEX_MCP_RO_DSN=postgres://") {
		t.Errorf("env file after adding a variable:\n%s", after)
	}
	if !h.db.role {
		t.Error("the read-only role was not created")
	}
}
