package skillpack

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func envWith(home, cwd string, vars map[string]string) Env {
	return Env{Home: home, Cwd: cwd, Getenv: func(k string) string { return vars[k] }}
}

func TestSkillsDirUserScope(t *testing.T) {
	home := "/home/u"
	cases := []struct {
		client Client
		vars   map[string]string
		want   string
	}{
		{ClaudeCode, nil, "/home/u/.claude/skills"},
		{ClaudeCode, map[string]string{"CLAUDE_CONFIG_DIR": "/cfg/claude"}, "/cfg/claude/skills"},
		{Codex, nil, "/home/u/.codex/skills"},
		{Codex, map[string]string{"CODEX_HOME": "/srv/codex"}, "/srv/codex/skills"},
		{Codex, map[string]string{"CODEX_HOME": "  "}, "/home/u/.codex/skills"},
		{Hermes, nil, "/home/u/.hermes/skills"},
		{Hermes, map[string]string{"HERMES_HOME": "/opt/hermes"}, "/opt/hermes/skills"},
		{Hermes, map[string]string{"HERMES_HOME": "~/profiles/work"}, "/home/u/profiles/work/skills"},
		{Hermes, map[string]string{"HERMES_HOME": "$BASE/h", "BASE": "/data"}, "/data/h/skills"},
		{Hermes, map[string]string{"HERMES_DATA_DIR_SUFFIX": "-dev"}, "/home/u/.hermes-dev/skills"},
		{ClaudeCode, map[string]string{"CLAUDE_CONFIG_DIR": "rel/claude"}, "/work/rel/claude/skills"},
	}
	for _, c := range cases {
		got, err := SkillsDir(c.client, User, envWith(home, "/work", c.vars))
		if err != nil {
			t.Errorf("%s %v: %v", c.client, c.vars, err)
			continue
		}
		if got != c.want {
			t.Errorf("%s %v: got %s, want %s", c.client, c.vars, got, c.want)
		}
	}
	if _, err := SkillsDir(Codex, User, envWith("", "/work", nil)); err == nil {
		t.Error("no home and no CODEX_HOME should be an error")
	}
}

func TestSkillsDirProjectScope(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(root, "a", "b")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	env := envWith("/home/u", sub, map[string]string{"CODEX_HOME": "/ignored"})
	for c, want := range map[Client]string{
		ClaudeCode: filepath.Join(root, ".claude", "skills"),
		Codex:      filepath.Join(root, ".agents", "skills"),
		Hermes:     filepath.Join(root, ".agents", "skills"),
	} {
		got, err := SkillsDir(c, Project, env)
		if err != nil || got != want {
			t.Errorf("%s project: got %s %v, want %s", c, got, err, want)
		}
	}

	// Outside a checkout the working directory is the root.
	plain := t.TempDir()
	if got, _ := SkillsDir(Codex, Project, envWith("/home/u", plain, nil)); got != filepath.Join(plain, ".agents", "skills") {
		t.Errorf("project scope outside git: %s", got)
	}
}

func TestTargetsMergeSharedDirectories(t *testing.T) {
	root := t.TempDir()
	env := envWith("/home/u", root, nil)

	got, err := Targets(AllClients, Project, "", env)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("project targets = %+v, want 2 (Codex and Hermes share .agents/skills)", got)
	}
	if got[0].Dir != filepath.Join(root, ".claude", "skills", Name) || !slices.Equal(got[0].Clients, []Client{ClaudeCode}) {
		t.Errorf("first target = %+v", got[0])
	}
	if got[1].Dir != filepath.Join(root, ".agents", "skills", Name) || !slices.Equal(got[1].Clients, []Client{Codex, Hermes}) {
		t.Errorf("second target = %+v", got[1])
	}

	user, err := Targets(AllClients, User, "", env)
	if err != nil || len(user) != 3 {
		t.Fatalf("user targets = %+v %v", user, err)
	}

	custom, err := Targets([]Client{Codex}, User, "out", env)
	if err != nil || len(custom) != 1 || custom[0].Dir != filepath.Join(root, "out", Name) || custom[0].Scope != "" {
		t.Fatalf("--dir target = %+v %v", custom, err)
	}
}

func TestParseClientsAndScope(t *testing.T) {
	if cs, err := ParseClients("all"); err != nil || !slices.Equal(cs, AllClients) {
		t.Errorf("all = %v %v", cs, err)
	}
	if cs, err := ParseClients("hermes"); err != nil || !slices.Equal(cs, []Client{Hermes}) {
		t.Errorf("hermes = %v %v", cs, err)
	}
	if _, err := ParseClients("cursor"); err == nil {
		t.Error("unknown client accepted")
	}
	if _, err := ParseScope("system"); err == nil {
		t.Error("unknown scope accepted")
	}
}

func TestGitRoot(t *testing.T) {
	repo := t.TempDir()
	// A worktree has a .git file instead of a directory.
	if err := os.WriteFile(filepath.Join(repo, ".git"), []byte("gitdir: /elsewhere\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(repo, "x", "y")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if root, ok := GitRoot(sub); !ok || root != repo {
		t.Errorf("GitRoot(%s) = %s %t, want %s", sub, root, ok, repo)
	}
	plain := t.TempDir()
	if _, ok := GitRoot(plain); ok {
		// Only possible if a temp-dir ancestor is a checkout; ProjectRoot must still be sane.
		t.Logf("temp dir %s sits inside a git checkout", plain)
	} else if ProjectRoot(plain) != plain {
		t.Errorf("ProjectRoot outside a checkout = %s, want %s", ProjectRoot(plain), plain)
	}
}
