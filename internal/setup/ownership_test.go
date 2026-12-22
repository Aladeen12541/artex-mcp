package setup

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"artex-mcp/internal/artexapi"
)

// Setup never deletes or overwrites a resource it cannot prove it created
// and still holds as it left it: such a resource is left in place, reported,
// and handed back to the operator.

// A user deleted and created again under setup's name is someone else's.
func TestRollbackKeepsReplacedUser(t *testing.T) {
	h := newHarness(t)
	if err := h.apply("codex"); err != nil {
		t.Fatal(err)
	}
	delete(h.db.users, "artex-mcp")
	h.db.users["artex-mcp"] = "a-replacement-password"
	h.db.calls = nil
	res, err := h.rollbackResult()
	if err != nil {
		t.Fatalf("rollback: %v\n%s", err, h.out.String())
	}
	if h.db.users["artex-mcp"] != "a-replacement-password" {
		t.Fatalf("rollback deleted the replacement user:\n%s", h.out.String())
	}
	if len(res.Kept) != 1 || res.Kept[0].Kind != kindServiceUser || res.Kept[0].What != "ARTEX user artex-mcp" ||
		!strings.Contains(res.Kept[0].Reason, "not the one setup created (id 1)") || !res.Kept[0].Since.Equal(h.now) {
		t.Errorf("result %+v", res)
	}
	// The delete named the recorded id: the replacement has another one.
	if !slices.Contains(h.db.calls, "delete-user 1 artex-mcp") {
		t.Errorf("db calls %v", h.db.calls)
	}
	m := h.manifest()
	if len(m.Steps) != 0 || len(m.Released) != 1 || m.Released[0].ID != 1 || m.Released[0].Reason != res.Kept[0].Reason {
		t.Errorf("journal: steps %+v, released %+v", m.Steps, m.Released)
	}
	if !strings.Contains(h.out.String(), "left      ARTEX user artex-mcp: a user with this name exists, but it is not the one setup created") {
		t.Errorf("the kept user is not reported:\n%s", h.out.String())
	}
	if h.db.role || len(h.artex.profiles) != 0 {
		t.Errorf("rollback stopped at the user: role %v, profiles %+v", h.db.role, h.artex.profiles)
	}
}

// A state file setup did not write is a conflict before anything changes,
// and it is never replaced.
func TestApplyNeverReplacesForeignStateFiles(t *testing.T) {
	for _, name := range []string{ProfilesFile, EnvFile} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			if err := os.MkdirAll(h.dir, 0o700); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(h.dir, name)
			if err := os.WriteFile(path, []byte("[]\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			err := h.apply("codex")
			if err == nil || !strings.Contains(err.Error(), "nothing was changed") {
				t.Fatalf("apply = %v\n%s", err, h.out.String())
			}
			if got, err := os.ReadFile(path); err != nil || string(got) != "[]\n" {
				t.Errorf("%s was replaced: %q, %v", name, got, err)
			}
			if !strings.Contains(h.out.String(), "CONFLICT  ") || !strings.Contains(h.out.String(), path+": exists and was not written by setup") {
				t.Errorf("the conflict is not reported:\n%s", h.out.String())
			}
			if len(h.db.calls) != 0 || len(h.artex.calls) != 0 {
				t.Errorf("a refused apply changed something: db %v, ARTEX %v", h.db.calls, h.artex.calls)
			}
			if _, err := os.Stat(filepath.Join(h.dir, ManifestFile)); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("a refused apply wrote a manifest: %v", err)
			}
		})
	}
}

// A profile changed in ARTEX in any setting setup wrote is left alone.
func TestRollbackKeepsChangedProfiles(t *testing.T) {
	cases := []struct {
		name string
		edit func(p *artexapi.Profile)
		want string
	}{
		{"renamed", func(p *artexapi.Profile) { p.Name = "Operator's profile" }, `renamed to "Operator's profile"`},
		{"model", func(p *artexapi.Profile) { p.Model = "gpt-5" }, "model is now gpt-5"},
		{"base URL", func(p *artexapi.Profile) { p.BaseURL = "https://user:pw@api.example.com/v1" }, "base URL changed"},
		{"format", func(p *artexapi.Profile) { p.Format = "anthropic" }, "format is now anthropic"},
		{"streaming", func(p *artexapi.Profile) { p.Streaming = false }, "streaming is off"},
		{"failover pool", func(p *artexapi.Profile) { p.PoolExclude = false }, "it is in ARTEX's failover pool"},
		{"session header", func(p *artexapi.Profile) { p.SessionHeaderKey = "X-Other" }, "session header changed"},
		{"session header mode", func(p *artexapi.Profile) { p.SessionHeaderMode = "off" }, "session header changed"},
		{"session recovery", func(p *artexapi.Profile) { p.SessionRecoveryMode = "replay" }, "session recovery is now replay"},
		{"prompt cache key", func(p *artexapi.Profile) { p.PromptCacheKeyMode = "session" }, "prompt cache key is now session"},
		{"API key", func(p *artexapi.Profile) { p.APIKeyHint = "…zzzz" }, "API key changed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			if err := h.apply("codex"); err != nil {
				t.Fatal(err)
			}
			id := int64(h.artex.byName("Codex (MCP)").ID)
			h.artex.edit(id, tc.edit)
			if err := h.rollback(); err != nil {
				t.Fatalf("rollback: %v\n%s", err, h.out.String())
			}
			out := h.out.String()
			if len(h.artex.profiles) != 1 || int64(h.artex.profiles[0].ID) != id {
				t.Fatalf("profiles left: %+v\n%s", h.artex.profiles, out)
			}
			if !strings.Contains(out, `left      ARTEX profile #101 "Codex (MCP)": changed in ARTEX since setup created it (`+tc.want) {
				t.Errorf("the kept profile is not reported with %q:\n%s", tc.want, out)
			}
			if strings.Contains(out, "user:pw") || strings.Contains(out, "zzzz") {
				t.Errorf("the report shows a base URL or key hint:\n%s", out)
			}
		})
	}
}

// A state file changed since setup wrote it is left in place; one that was
// not changed is deleted.
func TestRollbackKeepsChangedStateFiles(t *testing.T) {
	cases := []struct {
		name, what string
		edit       func(data []byte) []byte
	}{
		{EnvFile, "env file", func(data []byte) []byte { return append(data, "# my note\n"...) }},
		{ProfilesFile, "profiles file", func(data []byte) []byte {
			return []byte(strings.Replace(string(data), `"Codex (MCP)"`, `"Mine"`, 1))
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			if err := h.apply("codex"); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(h.dir, tc.name)
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			edited := tc.edit(data)
			if err := os.WriteFile(path, edited, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := h.rollback(); err != nil {
				t.Fatalf("rollback: %v\n%s", err, h.out.String())
			}
			if got, err := os.ReadFile(path); err != nil || string(got) != string(edited) {
				t.Fatalf("rollback deleted or changed the edited %s: %v\n%s", tc.name, err, h.out.String())
			}
			if !strings.Contains(h.out.String(), "left      "+tc.what+" "+path+": changed since setup wrote it") {
				t.Errorf("the kept file is not reported:\n%s", h.out.String())
			}
			for _, other := range []string{EnvFile, ProfilesFile} {
				if other == tc.name {
					continue
				}
				if _, err := os.Stat(filepath.Join(h.dir, other)); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("the unchanged %s was not deleted: %v", other, err)
				}
			}
		})
	}
}

// rewriteManifest rewrites the manifest with the version, applying edit to
// each step, as an older artex-mcp would have written it.
func rewriteManifest(t *testing.T, h *harness, version int, edit func(s map[string]any)) {
	t.Helper()
	path := filepath.Join(h.dir, ManifestFile)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatal(err)
	}
	m["version"] = version
	for _, s := range m["steps"].([]any) {
		edit(s.(map[string]any))
	}
	if data, err = json.Marshal(m); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// oldManifest rewrites the manifest as an artex-mcp without ownership
// records wrote it: version 1, no user id, no role OID, no file checksums.
func oldManifest(t *testing.T, h *harness) {
	t.Helper()
	rewriteManifest(t, h, 1, func(s map[string]any) {
		delete(s, "sha256")
		delete(s, "oid")
		if s["kind"] == kindServiceUser {
			delete(s, "id")
		}
	})
}

// manifestWithoutRoleOID rewrites the manifest as artex-mcp wrote it before
// it recorded the read-only role's OID: version 2.
func manifestWithoutRoleOID(t *testing.T, h *harness) {
	t.Helper()
	rewriteManifest(t, h, 2, func(s map[string]any) { delete(s, "oid") })
}

// A manifest that records no user id, no role OID and no checksums cannot
// prove what setup created: rollback leaves the user, the role and the files.
// Apply records them when it can prove them, after which rollback removes
// everything.
func TestRollbackOfAnOldManifest(t *testing.T) {
	t.Run("rollback", func(t *testing.T) {
		h := newHarness(t)
		if err := h.apply("codex"); err != nil {
			t.Fatal(err)
		}
		oldManifest(t, h)
		h.db.calls = nil
		if err := h.rollback(); err != nil {
			t.Fatalf("rollback: %v\n%s", err, h.out.String())
		}
		out := h.out.String()
		if _, ok := h.db.users["artex-mcp"]; !ok {
			t.Errorf("rollback deleted a user it cannot prove it created:\n%s", out)
		}
		if !h.db.role || len(h.db.calls) != 0 {
			t.Errorf("rollback dropped a role it cannot prove it created (db calls %v):\n%s", h.db.calls, out)
		}
		for _, f := range []string{EnvFile, ProfilesFile} {
			if _, err := os.Stat(filepath.Join(h.dir, f)); err != nil {
				t.Errorf("rollback deleted %s although it cannot prove setup wrote it: %v", f, err)
			}
		}
		for _, want := range []string{
			"left      ARTEX user artex-mcp: setup cannot tell that it is the user it created",
			"left      read-only role artex_brain_ro: setup cannot tell that it is the role it created: " +
				"the manifest, written by an older artex-mcp, records no role OID; drop it with deploy/sql/brain_ro_drop.sql if it should go",
			"left      profiles file " + filepath.Join(h.dir, ProfilesFile) + ": setup cannot tell that it wrote it",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("rollback output lacks %q:\n%s", want, out)
			}
		}
		if len(h.artex.profiles) != 0 {
			t.Errorf("profiles %+v", h.artex.profiles)
		}
	})
	t.Run("apply first", func(t *testing.T) {
		h := newHarness(t)
		if err := h.apply("codex"); err != nil {
			t.Fatal(err)
		}
		oldManifest(t, h)
		if err := h.apply("codex"); err != nil {
			t.Fatalf("apply: %v\n%s", err, h.out.String())
		}
		if !strings.Contains(h.out.String(), "kept      ARTEX user artex-mcp (recorded its id)") ||
			!strings.Contains(h.out.String(), "updated   read-only role artex_brain_ro and the brain_ro views (recorded its OID)") ||
			!strings.Contains(h.out.String(), "kept      env file "+filepath.Join(h.dir, EnvFile)+" (recorded its checksum)") {
			t.Errorf("apply does not say it recorded the id, OID and checksum:\n%s", h.out.String())
		}
		if m := h.manifest(); m.Version != manifestVersion || m.Steps[1].ID != 1 || m.Steps[2].OID != h.db.roleOID ||
			m.Steps[0].SHA256 == "" || m.Steps[len(m.Steps)-1].SHA256 == "" {
			t.Errorf("manifest after apply: %+v", m)
		}
		if err := h.rollback(); err != nil {
			t.Fatalf("rollback: %v\n%s", err, h.out.String())
		}
		if len(h.db.users) != 0 || h.db.role || len(h.artex.profiles) != 0 || strings.Contains(h.out.String(), "left ") {
			t.Errorf("rollback left something after apply recorded the ids:\n%s", h.out.String())
		}
		entries, _ := os.ReadDir(h.dir)
		for _, e := range entries {
			if e.Name() != lockFile {
				t.Errorf("left in the state directory: %s", e.Name())
			}
		}
	})
}

// What rollback handed back stays handed back: a second rollback leaves it
// alone and lists it again, and apply treats it as someone else's.
func TestRollbackHandsBackOnce(t *testing.T) {
	h := newHarness(t)
	if err := h.apply("codex"); err != nil {
		t.Fatal(err)
	}
	h.artex.edit(int64(h.artex.byName("Codex (MCP)").ID), func(p *artexapi.Profile) { p.Name = "Mine now" })
	delete(h.db.users, "artex-mcp")
	h.db.users["artex-mcp"] = "a-replacement-password"
	if err := h.rollback(); err != nil {
		t.Fatalf("rollback: %v\n%s", err, h.out.String())
	}
	h.artex.calls, h.db.calls = nil, nil
	res, err := h.rollbackResult()
	if err != nil {
		t.Fatalf("second rollback: %v\n%s", err, h.out.String())
	}
	out := h.out.String()
	if len(res.Kept) != 2 || res.Kept[0].Kind != kindProfile || res.Kept[1].Kind != kindServiceUser {
		t.Errorf("second rollback result %+v", res)
	}
	if _, err := os.Stat(filepath.Join(h.dir, ManifestFile)); err != nil {
		t.Errorf("the manifest, which lists what was handed back, is gone: %v", err)
	}
	if len(h.artex.calls) != 0 || len(h.db.calls) != 0 {
		t.Errorf("the second rollback touched something: ARTEX %v, db %v", h.artex.calls, h.db.calls)
	}
	for _, want := range []string{`left      ARTEX profile #101 "Codex (MCP)"`, "left      ARTEX user artex-mcp"} {
		if !strings.Contains(out, want) {
			t.Errorf("the second rollback does not list %q:\n%s", want, out)
		}
	}
	if h.artex.byName("Mine now") == nil || h.db.users["artex-mcp"] != "a-replacement-password" {
		t.Error("the second rollback deleted what the first one handed back")
	}
	if err := h.apply("codex"); err == nil || !strings.Contains(h.out.String(), "CONFLICT  ARTEX user artex-mcp: an ARTEX user with this name exists") {
		t.Errorf("apply over a handed-back user = %v\n%s", err, h.out.String())
	}
}

// Apply refuses, before any change, to write over a profiles file it wrote
// that changed since, to adopt a user that replaced the one it created, and
// to apply the views and password to a role that replaced the one it created
// or that it cannot prove it created.
func TestApplyRefusesChangedResources(t *testing.T) {
	cases := []struct {
		name    string
		change  func(t *testing.T, h *harness)
		wantOut string
	}{
		{"profiles file", func(t *testing.T, h *harness) {
			if err := os.WriteFile(filepath.Join(h.dir, ProfilesFile), []byte("{\"mine\": true}\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}, "CONFLICT  profiles file " + "%s: changed since setup wrote it; move it away"},
		{"replaced user", func(t *testing.T, h *harness) {
			pw := h.db.users["artex-mcp"]
			delete(h.db.users, "artex-mcp")
			h.db.users["artex-mcp"] = pw + "-new"
		}, "CONFLICT  ARTEX user artex-mcp: a user with this name exists, but it is not the one setup created (id 1)"},
		{"profiles file not provable", func(t *testing.T, h *harness) {
			oldManifest(t, h)
			if err := os.WriteFile(filepath.Join(h.dir, ProfilesFile), []byte("{}\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}, "CONFLICT  profiles file " + "%s: setup cannot tell that it wrote it"},
		{"replaced role", func(t *testing.T, h *harness) {
			h.db.replaceRole("someone-elses-password-1")
		}, "CONFLICT  read-only role artex_brain_ro and the brain_ro views: a role with this name exists, " +
			"but it is not the one setup created (OID 16384): it was replaced; drop it with deploy/sql/brain_ro_drop.sql if it is a leftover"},
		{"role not provable", func(t *testing.T, h *harness) {
			// A manifest without the OID, and a role that does not accept
			// the env file's read-only DSN: setup cannot tell it is its own.
			manifestWithoutRoleOID(t, h)
			h.db.rolePW = "changed-by-the-operator-1"
		}, "CONFLICT  read-only role artex_brain_ro and the brain_ro views: the manifest records no OID for it and " +
			"setup cannot log in as it with the read-only DSN in the env file, so setup cannot tell that it created it"},
		{"role not provable, replaced", func(t *testing.T, h *harness) {
			manifestWithoutRoleOID(t, h)
			h.db.replaceRole("someone-elses-password-1")
		}, "CONFLICT  read-only role artex_brain_ro and the brain_ro views: the manifest records no OID for it"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			if err := h.apply("codex"); err != nil {
				t.Fatal(err)
			}
			tc.change(t, h)
			before, _ := os.ReadFile(filepath.Join(h.dir, ManifestFile))
			h.db.calls, h.artex.calls = nil, nil
			err := h.apply("codex", "hermes")
			if err == nil || !strings.Contains(err.Error(), "nothing was changed") {
				t.Fatalf("apply = %v\n%s", err, h.out.String())
			}
			want := tc.wantOut
			if strings.Contains(want, "%s") {
				want = strings.Replace(want, "%s", filepath.Join(h.dir, ProfilesFile), 1)
			}
			if !strings.Contains(h.out.String(), want) {
				t.Errorf("output lacks %q:\n%s", want, h.out.String())
			}
			after, _ := os.ReadFile(filepath.Join(h.dir, ManifestFile))
			if len(h.db.calls) != 0 || len(h.artex.calls) != 0 || string(before) != string(after) {
				t.Errorf("a refused apply changed something: db %v, ARTEX %v", h.db.calls, h.artex.calls)
			}
		})
	}
}

// Apply keeps adding variables to an env file with the operator's lines in
// it, but no longer claims the file: rollback leaves it.
func TestEnvFileWithOperatorLinesIsLeft(t *testing.T) {
	h := newHarness(t)
	h.cfg.Artex.RODSNEnv = ""
	if err := h.apply("codex"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(h.dir, EnvFile)
	data, _ := os.ReadFile(path)
	if err := os.WriteFile(path, append(data, "MY_OWN=1\n"...), 0o600); err != nil {
		t.Fatal(err)
	}
	h.cfg.Artex.RODSNEnv = "ARTEX_MCP_RO_DSN"
	if err := h.apply("codex"); err != nil {
		t.Fatalf("apply: %v\n%s", err, h.out.String())
	}
	if !strings.Contains(h.out.String(), "updated   env file "+path+" (generated ARTEX_MCP_RO_DSN): it changed since setup wrote it, so rollback will leave it") {
		t.Errorf("apply does not warn:\n%s", h.out.String())
	}
	if err := h.rollback(); err != nil {
		t.Fatalf("rollback: %v\n%s", err, h.out.String())
	}
	if got, err := os.ReadFile(path); err != nil || !strings.Contains(string(got), "MY_OWN=1\n") {
		t.Errorf("rollback deleted the env file with the operator's line: %v\n%s", err, h.out.String())
	}
}

func TestCreateFileAtomicNeverReplaces(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "f")
	if err := createFileAtomic(path, []byte("one")); err != nil {
		t.Fatal(err)
	}
	if err := createFileAtomic(path, []byte("two")); !errors.Is(err, os.ErrExist) {
		t.Fatalf("second create = %v, want ErrExist", err)
	}
	if err := os.Symlink(filepath.Join(dir, "elsewhere"), filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if err := createFileAtomic(filepath.Join(dir, "link"), []byte("three")); !errors.Is(err, os.ErrExist) {
		t.Fatalf("create over a symlink = %v, want ErrExist", err)
	}
	if got, _ := os.ReadFile(path); string(got) != "one" {
		t.Errorf("content %q", got)
	}
	if m := fileMode(t, path); m != 0o600 {
		t.Errorf("mode %04o", m)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 2 {
		t.Errorf("left behind: %v", entries)
	}
	if _, err := os.Lstat(filepath.Join(dir, "elsewhere")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("created through the symlink: %v", err)
	}
}

// Apply records the OID of the read-only role it creates, and updates only
// the role with that OID afterwards.
func TestApplyRecordsRoleOID(t *testing.T) {
	h := newHarness(t)
	if err := h.apply("codex"); err != nil {
		t.Fatal(err)
	}
	if s := h.roleStep(); s.OID != 16384 || s.OID != h.db.roleOID || s.State != stateDone {
		t.Fatalf("role step %+v; the role's OID is %d", s, h.db.roleOID)
	}
	if !slices.Contains(h.db.calls, "apply-role 0") {
		t.Errorf("the create did not ask for a new role: db calls %v", h.db.calls)
	}
	h.db.calls = nil
	if err := h.apply("codex"); err != nil {
		t.Fatalf("second apply: %v\n%s", err, h.out.String())
	}
	if !slices.Equal(h.db.calls, []string{"apply-role 16384"}) || h.roleStep().OID != 16384 {
		t.Errorf("second apply: db calls %v, role step %+v", h.db.calls, h.roleStep())
	}
}

// A manifest written before setup recorded the role's OID gets it on the
// next apply: the read-only DSN in the env file, whose password setup
// generated, logs in as the role. Rollback then drops the role.
func TestApplyRecordsRoleOIDOfAnOldManifest(t *testing.T) {
	h := newHarness(t)
	if err := h.apply("codex"); err != nil {
		t.Fatal(err)
	}
	manifestWithoutRoleOID(t, h)
	if s := h.roleStep(); s.OID != 0 {
		t.Fatalf("the rewritten manifest still records OID %d", s.OID)
	}
	h.db.calls = nil
	if err := h.apply("codex"); err != nil {
		t.Fatalf("apply: %v\n%s", err, h.out.String())
	}
	if !strings.Contains(h.out.String(), "updated   read-only role artex_brain_ro and the brain_ro views (recorded its OID)") {
		t.Errorf("apply does not say it recorded the OID:\n%s", h.out.String())
	}
	if m := h.manifest(); m.Version != manifestVersion || h.roleStep().OID != 16384 || !slices.Equal(h.db.calls, []string{"apply-role 16384"}) {
		t.Errorf("manifest version %d, role step %+v, db calls %v", m.Version, h.roleStep(), h.db.calls)
	}
	if err := h.rollback(); err != nil || h.db.role {
		t.Errorf("rollback = %v, role left: %v\n%s", err, h.db.role, h.out.String())
	}
}

// With artex.ro_dsn_env empty, apply leaves the role alone, so a role it
// cannot prove is kept rather than a conflict, and rollback leaves it.
func TestUnprovableRoleKeptWhenNotRefreshed(t *testing.T) {
	h := newHarness(t)
	if err := h.apply("codex"); err != nil {
		t.Fatal(err)
	}
	manifestWithoutRoleOID(t, h)
	h.cfg.Artex.RODSNEnv = ""
	h.db.calls = nil
	if err := h.apply("codex"); err != nil {
		t.Fatalf("apply: %v\n%s", err, h.out.String())
	}
	if !strings.Contains(h.out.String(), "kept      read-only role artex_brain_ro and the brain_ro views: the manifest records no OID for it") ||
		len(h.db.calls) != 0 || h.roleStep().OID != 0 {
		t.Errorf("apply: db calls %v, role step %+v\n%s", h.db.calls, h.roleStep(), h.out.String())
	}
	res, err := h.rollbackResult()
	if err != nil || !h.db.role || len(res.Kept) != 1 || res.Kept[0].Kind != kindReadOnlyRole {
		t.Errorf("rollback = %v, role %v, kept %+v\n%s", err, h.db.role, res.Kept, h.out.String())
	}
}

// Rollback drops the role with the recorded OID, and names that OID.
func TestRollbackDropsRoleWithRecordedOID(t *testing.T) {
	h := newHarness(t)
	if err := h.apply("codex"); err != nil {
		t.Fatal(err)
	}
	h.db.calls = nil
	res, err := h.rollbackResult()
	if err != nil {
		t.Fatalf("rollback: %v\n%s", err, h.out.String())
	}
	if h.db.role || len(res.Kept) != 0 || !slices.Contains(h.db.calls, "drop-role 16384") ||
		!strings.Contains(h.out.String(), "dropped   read-only role artex_brain_ro and the brain_ro views") {
		t.Errorf("role %v, kept %+v, db calls %v\n%s", h.db.role, res.Kept, h.db.calls, h.out.String())
	}
}

// A role dropped and created again under setup's name is someone else's:
// rollback leaves it, says why, and hands it back.
func TestRollbackKeepsReplacedRole(t *testing.T) {
	h := newHarness(t)
	if err := h.apply("codex"); err != nil {
		t.Fatal(err)
	}
	h.db.replaceRole("someone-elses-password-1")
	h.db.calls = nil
	res, err := h.rollbackResult()
	if err != nil {
		t.Fatalf("rollback: %v\n%s", err, h.out.String())
	}
	if !h.db.role || h.db.rolePW != "someone-elses-password-1" {
		t.Fatalf("rollback dropped the replacement role:\n%s", h.out.String())
	}
	const reason = "a role with this name exists, but it is not the one setup created (OID 16384): it was replaced; " +
		"drop it with deploy/sql/brain_ro_drop.sql if it should go"
	if len(res.Kept) != 1 || res.Kept[0].Kind != kindReadOnlyRole || res.Kept[0].What != "read-only role artex_brain_ro" ||
		res.Kept[0].Reason != reason || !res.Kept[0].Since.Equal(h.now) {
		t.Errorf("result %+v", res)
	}
	// The drop named the recorded OID: the replacement has another one.
	if !slices.Contains(h.db.calls, "drop-role 16384") {
		t.Errorf("db calls %v", h.db.calls)
	}
	m := h.manifest()
	if len(m.Steps) != 0 || len(m.Released) != 1 || m.Released[0].OID != 16384 || m.Released[0].Reason != reason {
		t.Errorf("journal: steps %+v, released %+v", m.Steps, m.Released)
	}
	if !strings.Contains(h.out.String(), "left      read-only role artex_brain_ro: "+reason) {
		t.Errorf("the kept role is not reported:\n%s", h.out.String())
	}
	if len(h.db.users) != 0 || len(h.artex.profiles) != 0 {
		t.Errorf("rollback stopped at the role: users %v, profiles %+v", h.db.users, h.artex.profiles)
	}
}

// A role rollback handed back stays handed back: a second rollback leaves it
// alone and lists it again, and apply treats it as someone else's.
func TestRollbackHandsBackRoleOnce(t *testing.T) {
	h := newHarness(t)
	if err := h.apply("codex"); err != nil {
		t.Fatal(err)
	}
	h.db.replaceRole("someone-elses-password-1")
	first, err := h.rollbackResult()
	if err != nil {
		t.Fatalf("rollback: %v\n%s", err, h.out.String())
	}
	h.db.calls = nil
	res, err := h.rollbackResult()
	if err != nil {
		t.Fatalf("second rollback: %v\n%s", err, h.out.String())
	}
	if !slices.Equal(res.Kept, first.Kept) || len(res.Kept) != 1 || res.Kept[0].Kind != kindReadOnlyRole || len(h.db.calls) != 0 {
		t.Errorf("second rollback: result %+v (first %+v), db calls %v", res, first, h.db.calls)
	}
	if !strings.Contains(h.out.String(), "left      read-only role artex_brain_ro: a role with this name exists") {
		t.Errorf("the second rollback does not list the role:\n%s", h.out.String())
	}
	if !h.db.role || h.db.rolePW != "someone-elses-password-1" {
		t.Error("the second rollback dropped what the first one handed back")
	}
	if err := h.apply("codex"); err == nil ||
		!strings.Contains(h.out.String(), "CONFLICT  read-only role artex_brain_ro and the brain_ro views: the role exists and was not created by setup") {
		t.Errorf("apply over a handed-back role = %v\n%s", err, h.out.String())
	}
}

// A pending role step (the apply did not finish) is setup's role only if the
// read-only DSN in the env file logs in as it: rollback drops it then, and
// leaves it otherwise.
func TestRollbackPendingRoleNeedsProof(t *testing.T) {
	for _, foreign := range []bool{false, true} {
		t.Run(fmt.Sprintf("foreign=%v", foreign), func(t *testing.T) {
			h := newHarness(t)
			h.db.applyErr, h.db.appliedAnyway = errors.New("connection reset"), !foreign
			if err := h.apply("codex"); err == nil {
				t.Fatal("apply succeeded although the role's apply failed")
			}
			if s := h.roleStep(); s.State != statePending || s.OID != 0 {
				t.Fatalf("role step %+v", s)
			}
			if foreign {
				h.db.replaceRole("created-by-someone-else")
			}
			res, err := h.rollbackResult()
			if err != nil {
				t.Fatalf("rollback: %v\n%s", err, h.out.String())
			}
			if !foreign {
				if h.db.role || len(res.Kept) != 0 {
					t.Errorf("the role setup created was left: role %v, kept %+v\n%s", h.db.role, res.Kept, h.out.String())
				}
				return
			}
			if !h.db.role || len(res.Kept) != 1 || res.Kept[0].Kind != kindReadOnlyRole ||
				!strings.Contains(res.Kept[0].Reason, "it exists, but setup cannot log in as it with the read-only DSN in the env file") {
				t.Errorf("role %v, kept %+v\n%s", h.db.role, res.Kept, h.out.String())
			}
		})
	}
}

// The role is checked again where apply changes it: one that appears, or is
// replaced, between the plan and the change is left alone, and apply stops.
func TestApplyStopsWhenRoleChangesMeanwhile(t *testing.T) {
	t.Run("appears", func(t *testing.T) {
		h := newHarness(t)
		h.db.beforeApply = func() { h.db.replaceRole("created-by-someone-else") }
		err := h.apply("codex")
		if err == nil || !strings.Contains(err.Error(), "a role named artex_brain_ro appeared while setup ran; it is not setup's, so setup stopped") {
			t.Fatalf("apply = %v\n%s", err, h.out.String())
		}
		if slices.ContainsFunc(h.manifest().Steps, func(s *step) bool { return s.Kind == kindReadOnlyRole }) ||
			h.db.rolePW != "created-by-someone-else" {
			t.Errorf("the manifest claims the role, or apply changed it: %+v", h.manifest().Steps)
		}
	})
	t.Run("replaced", func(t *testing.T) {
		h := newHarness(t)
		if err := h.apply("codex"); err != nil {
			t.Fatal(err)
		}
		h.db.beforeApply = func() { h.db.replaceRole("someone-elses-password-1") }
		err := h.apply("codex")
		if err == nil || !strings.Contains(err.Error(), "no longer the one setup created (OID 16384)") {
			t.Fatalf("apply = %v\n%s", err, h.out.String())
		}
		if h.db.rolePW != "someone-elses-password-1" || h.roleStep().OID != 16384 {
			t.Errorf("apply changed the replacement, or recorded it: role step %+v", h.roleStep())
		}
	})
}
