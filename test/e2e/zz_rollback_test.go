//go:build e2e

package e2e

import (
	"context"
	"regexp"
	"strings"
	"testing"
	"time"
)

// TestZZSetupRollback runs last: setup verify, then apply, which records what
// rollback checks before it removes anything (the ARTEX user's id, the hashes
// of the env and profiles files; a manifest written by an older setup gets
// them here), then rollback with artex-mcp stopped. Nothing was changed
// behind setup's back, so the rollback must remove everything it recorded and
// leave nothing in place: the ARTEX service user, the read-only role, the
// profiles and the state files are gone. Then it applies again (two passes,
// as on a fresh install: ARTEX checks a profile's host, so the profiles need
// artex-mcp running) and a third time, which must change nothing. The lab
// ends as it started: set up and verified.
func TestZZSetupRollback(t *testing.T) {
	s := getSuite(t)
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	step := func(what string, args ...string) string {
		t.Helper()
		out, err := labScript(ctx, args...)
		if err != nil {
			t.Fatalf("%s: %v\n%s", what, err, lastLines(out, 8))
		}
		return out
	}
	restored := false
	t.Cleanup(func() {
		if restored {
			return
		}
		// Leave a usable lab even when the test failed half way.
		cctx, ccancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer ccancel()
		_, _ = labScript(cctx, "mcp-setup", "apply")
		_, _ = labScript(cctx, "mcp-up")
		_, _ = labScript(cctx, "mcp-setup", "apply")
	})

	out := step("setup verify", "mcp-setup", "verify")
	if !regexp.MustCompile(`All \d+ checks passed`).MatchString(out) {
		t.Fatalf("setup verify did not pass:\n%s", lastLines(out, 8))
	}
	step("setup apply", "mcp-setup", "apply")
	step("stop artex-mcp", "exec", "docker", "compose", "--profile", "mcp", "stop", "artex-mcp")
	out = step("setup rollback", "mcp-setup", "rollback")
	if !strings.Contains(out, "everything setup recorded is gone") {
		t.Fatalf("setup rollback left something in place or did not complete:\n%s", lastLines(out, 12))
	}
	t.Logf("rollback: %d lines of progress, complete after %s", strings.Count(out, "\n"), time.Since(start).Round(time.Second))

	// Everything setup made is gone.
	if n := psqlCount(t, ctx, `SELECT count(*) FROM users WHERE lower(username) = 'artex-mcp'`); n != "0" {
		t.Errorf("the ARTEX service user is still there (%s rows)", n)
	}
	if n := psqlCount(t, ctx, `SELECT count(*) FROM pg_roles WHERE rolname = 'artex_brain_ro'`); n != "0" {
		t.Errorf("the read-only role is still there (%s rows)", n)
	}
	ps, err := s.api.profiles(ctx)
	if err != nil {
		t.Fatalf("list profiles: %v", err)
	}
	for _, p := range ps {
		if strings.Contains(p.BaseURL, "artex-mcp:8790") {
			t.Errorf("profile %d %q (model %s) still points at artex-mcp", p.ID, p.Name, p.Model)
		}
	}
	files, err := labExec(ctx, "ls", "-A", labStateDir)
	if err != nil {
		t.Fatalf("list %s: %v", labStateDir, err)
	}
	for _, f := range []string{"manifest.json", "artex-mcp.env", "profiles.json"} {
		if strings.Contains("\n"+string(files)+"\n", "\n"+f+"\n") {
			t.Errorf("%s/%s is still there after rollback", labStateDir, f)
		}
	}
	if out, err := labScript(ctx, "mcp-setup", "verify"); err == nil {
		t.Errorf("setup verify passes after rollback:\n%s", lastLines(out, 5))
	}

	// Apply as on a fresh install: the first pass stops at the profiles
	// while artex-mcp is down; start it with the new env file; apply again.
	first, _ := labScript(ctx, "mcp-setup", "apply")
	step("start artex-mcp", "mcp-up")
	second := step("setup apply (second pass)", "mcp-setup", "apply")
	t.Logf("apply: first pass %d lines, second pass %d lines", strings.Count(first, "\n"), strings.Count(second, "\n"))
	third := step("setup apply (idempotent)", "mcp-setup", "apply")
	if changed := applyChanges(third); len(changed) > 0 {
		t.Errorf("a third apply changed %q:\n%s", changed, lastLines(third, 12))
	}
	out = step("setup verify", "mcp-setup", "verify")
	if !regexp.MustCompile(`All \d+ checks passed`).MatchString(out) {
		t.Fatalf("setup verify after the re-apply:\n%s", lastLines(out, 8))
	}
	step("artex-mcp check", "exec", "docker", "compose", "--profile", "mcp", "exec", "-T", "artex-mcp", "/artex-mcp", "check", "--config", "/config/config.yaml")
	restored = true

	// The new profiles work: the agent's profile reaches artex-mcp again.
	pa, _, _ := s.profileIDs(t, ctx)
	t.Logf("rollback and re-apply: done after %s (agent profile now %d)", time.Since(start).Round(time.Second), pa)
}

var applyChangeRE = regexp.MustCompile(`^\s+(created|recreated|updated|deleted)\s+(.*)$`)

// applyChanges returns the progress lines of a setup apply that report a
// change. The read-only role's "updated" is not one: apply always applies
// the role's views and password again (internal/setup planRole), so that a
// changed ARTEX schema is picked up.
func applyChanges(out string) []string {
	var changed []string
	for _, line := range strings.Split(out, "\n") {
		m := applyChangeRE.FindStringSubmatch(line)
		if m == nil || (m[1] == "updated" && strings.HasPrefix(m[2], "read-only role ")) {
			continue
		}
		changed = append(changed, strings.TrimSpace(line))
	}
	return changed
}

// psqlCount runs a count query as the lab stack's Postgres owner.
func psqlCount(t *testing.T, ctx context.Context, query string) string {
	t.Helper()
	out, err := labExec(ctx, "docker", "exec", "lab-postgres-1", "psql", "-U", "artex", "-d", "artex", "-tAc", query)
	if err != nil {
		t.Fatalf("psql: %v", err)
	}
	return strings.TrimSpace(string(out))
}
