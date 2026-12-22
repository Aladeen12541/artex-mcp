package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"artex-mcp/internal/skillpack"
)

// skillHome points every client's home at a temporary directory.
func skillHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, "claude-config"))
	t.Setenv("CODEX_HOME", filepath.Join(home, "codex-home"))
	t.Setenv("HERMES_HOME", filepath.Join(home, "hermes-home"))
	return home
}

func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func TestSkillInstallUninstallAllUserScope(t *testing.T) {
	home := skillHome(t)
	dirs := []string{
		filepath.Join(home, "claude-config", "skills", "artex"),
		filepath.Join(home, "codex-home", "skills", "artex"),
		filepath.Join(home, "hermes-home", "skills", "artex"),
	}
	for range 2 { // the second run must succeed and change nothing
		if err := runSkill([]string{"install", "--client", "all"}); err != nil {
			t.Fatal(err)
		}
	}
	for _, d := range dirs {
		if !exists(filepath.Join(d, "SKILL.md")) || !exists(filepath.Join(d, skillpack.ManifestName)) {
			t.Fatalf("%s: skill not installed", d)
		}
	}

	if err := os.WriteFile(filepath.Join(dirs[1], "SKILL.md"), []byte("edited\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := runSkill([]string{"install", "--client", "codex"})
	if err == nil || !strings.Contains(err.Error(), "--force") {
		t.Fatalf("install over an edited file: %v", err)
	}
	if err := runSkill([]string{"install", "--client", "codex", "--force"}); err != nil {
		t.Fatal(err)
	}

	if err := runSkill([]string{"uninstall", "--client", "all"}); err != nil {
		t.Fatal(err)
	}
	for _, d := range dirs {
		if exists(d) {
			t.Errorf("%s left behind", d)
		}
	}
	if err := runSkill([]string{"uninstall", "--client", "all"}); err != nil {
		t.Fatalf("uninstalling twice: %v", err)
	}
}

func TestSkillInstallProjectScope(t *testing.T) {
	skillHome(t)
	repo := t.TempDir()
	if err := os.Mkdir(filepath.Join(repo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(repo, "pkg")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(sub)

	if err := runSkill([]string{"install", "--client", "all", "--scope", "project"}); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{".claude/skills/artex", ".agents/skills/artex"} {
		if !exists(filepath.Join(repo, d, "SKILL.md")) {
			t.Errorf("%s not installed at the repository root", d)
		}
	}
	// Codex and Hermes share .agents/skills: removing one keeps the files.
	if err := runSkill([]string{"uninstall", "--client", "codex", "--scope", "project"}); err != nil {
		t.Fatal(err)
	}
	if !exists(filepath.Join(repo, ".agents/skills/artex/SKILL.md")) {
		t.Error("uninstalling Codex removed files Hermes still uses")
	}
	if err := runSkill([]string{"uninstall", "--client", "all", "--scope", "project"}); err != nil {
		t.Fatal(err)
	}
	if exists(filepath.Join(repo, ".agents/skills/artex")) || exists(filepath.Join(repo, ".claude/skills/artex")) {
		t.Error("project uninstall left the skill behind")
	}
}

func TestSkillDirAndExport(t *testing.T) {
	skillHome(t)
	out := t.TempDir()
	if err := runSkill([]string{"install", "--dir", out}); err != nil {
		t.Fatal(err)
	}
	if !exists(filepath.Join(out, "artex", "SKILL.md")) {
		t.Fatal("--dir install missing")
	}
	if err := runSkill([]string{"uninstall", "--dir", out}); err != nil {
		t.Fatal(err)
	}

	plugin := filepath.Join(t.TempDir(), "plugin")
	if err := runSkill([]string{"export", "--format", "claude-plugin", "--out", plugin}); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{".claude-plugin/plugin.json", ".mcp.json", "skills/artex/SKILL.md"} {
		if !exists(filepath.Join(plugin, f)) {
			t.Errorf("plugin lacks %s", f)
		}
	}
	if err := runSkill([]string{"export", "--out", plugin}); err != nil {
		t.Fatal(err)
	}
	if !exists(filepath.Join(plugin, "artex", "SKILL.md")) {
		t.Error("skill export missing")
	}
}

func TestSkillFlagErrors(t *testing.T) {
	skillHome(t)
	for _, args := range [][]string{
		{},
		{"bogus"},
		{"install"},
		{"install", "--client", "cursor"},
		{"install", "--client", "codex", "--scope", "system"},
		{"install", "--dir", t.TempDir(), "--scope", "project"},
		{"install", "--client", "codex", "extra"},
		{"export"},
		{"export", "--out", t.TempDir(), "--format", "zip"},
		{"export", "--out", t.TempDir(), "--mcp-url", "http://x/mcp"},
	} {
		if err := runSkill(args); err == nil {
			t.Errorf("runSkill(%q) succeeded, want an error", args)
		}
	}
}
