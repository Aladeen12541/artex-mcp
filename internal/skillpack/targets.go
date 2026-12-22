package skillpack

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Client is an agent client the skill can be installed for.
type Client string

// The supported clients.
const (
	ClaudeCode Client = "claude-code"
	Codex      Client = "codex"
	Hermes     Client = "hermes"
)

// AllClients lists every supported client in a fixed order.
var AllClients = []Client{ClaudeCode, Codex, Hermes}

// ParseClients turns a --client value (one client or "all") into clients.
func ParseClients(v string) ([]Client, error) {
	switch v {
	case "all":
		return append([]Client(nil), AllClients...), nil
	case string(ClaudeCode), string(Codex), string(Hermes):
		return []Client{Client(v)}, nil
	default:
		return nil, fmt.Errorf("unknown client %q (use claude-code, codex, hermes or all)", v)
	}
}

// Scope selects a per-user or a per-project install.
type Scope string

// The install scopes.
const (
	User    Scope = "user"
	Project Scope = "project"
)

// ParseScope validates a --scope value.
func ParseScope(v string) (Scope, error) {
	switch Scope(v) {
	case User, Project:
		return Scope(v), nil
	default:
		return "", fmt.Errorf("unknown scope %q (use user or project)", v)
	}
}

// Env is what target resolution reads from the environment; tests inject it.
type Env struct {
	Home   string              // the user's home directory
	Cwd    string              // the working directory, for project scope
	Getenv func(string) string // environment lookup (CLAUDE_CONFIG_DIR, CODEX_HOME, HERMES_HOME, …)
}

// OSEnv returns the process environment.
func OSEnv() (Env, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return Env{}, err
	}
	home, _ := os.UserHomeDir() // only user scope needs it; SkillsDir reports its absence
	return Env{Home: home, Cwd: cwd, Getenv: os.Getenv}, nil
}

// SkillsDir returns the directory in which client c looks for skills at the
// given scope; the skill itself goes in SkillsDir/artex. The locations were
// verified per client (docs/skill.md):
//
//	claude-code user     $CLAUDE_CONFIG_DIR/skills   (default ~/.claude/skills)
//	codex       user     $CODEX_HOME/skills          (default ~/.codex/skills)
//	hermes      user     $HERMES_HOME/skills         (default ~/.hermes<HERMES_DATA_DIR_SUFFIX>/skills)
//	claude-code project  <root>/.claude/skills
//	codex       project  <root>/.agents/skills
//	hermes      project  <root>/.agents/skills       (shared with Codex; Hermes also reads
//	                                                  .hermes/skills, but the same skill in both
//	                                                  roots is refused as ambiguous)
//
// <root> is the nearest ancestor of the working directory that contains .git,
// or the working directory itself outside a repository.
func SkillsDir(c Client, s Scope, env Env) (string, error) {
	switch s {
	case User:
		var base string
		switch c {
		case ClaudeCode:
			base = env.lookup("CLAUDE_CONFIG_DIR")
			if base == "" {
				base = env.inHome(".claude")
			}
		case Codex:
			base = env.lookup("CODEX_HOME")
			if base == "" {
				base = env.inHome(".codex")
			}
		case Hermes:
			base = env.lookup("HERMES_HOME")
			if base != "" {
				base = expandHome(os.Expand(base, env.expandVar), env.Home)
			} else {
				base = env.inHome(".hermes" + env.getenv("HERMES_DATA_DIR_SUFFIX"))
			}
		default:
			return "", fmt.Errorf("unknown client %q", c)
		}
		if base == "" {
			return "", errors.New("cannot determine your home directory; pass --dir")
		}
		return env.abs(filepath.Join(base, "skills")), nil
	case Project:
		if env.Cwd == "" {
			return "", errors.New("cannot determine the working directory; pass --dir")
		}
		root := ProjectRoot(env.Cwd)
		switch c {
		case ClaudeCode:
			return filepath.Join(root, ".claude", "skills"), nil
		case Codex, Hermes:
			return filepath.Join(root, ".agents", "skills"), nil
		default:
			return "", fmt.Errorf("unknown client %q", c)
		}
	default:
		return "", fmt.Errorf("unknown scope %q", s)
	}
}

// ProjectRoot returns the nearest ancestor of dir (dir included) that contains
// a .git entry, or dir itself when there is none.
func ProjectRoot(dir string) string {
	if root, ok := GitRoot(dir); ok {
		return root
	}
	return filepath.Clean(dir)
}

// GitRoot returns the nearest ancestor of dir (dir included) that contains a
// .git entry (a directory, or a file in a worktree).
func GitRoot(dir string) (string, bool) {
	for d := filepath.Clean(dir); ; {
		if _, err := os.Lstat(filepath.Join(d, ".git")); err == nil {
			return d, true
		}
		parent := filepath.Dir(d)
		if parent == d {
			return "", false
		}
		d = parent
	}
}

// Target is one skill directory to install into or remove from, with the
// clients it serves (Codex and Hermes share one project directory).
type Target struct {
	Dir     string   // the skill directory: …/skills/artex
	Scope   Scope    // empty for --dir
	Clients []Client // the clients this directory serves
}

// Targets resolves the skill directories for clients at scope. A non-empty
// skillsDir (--dir) replaces the per-client locations with one directory.
// Targets that resolve to the same directory are merged.
func Targets(clients []Client, scope Scope, skillsDir string, env Env) ([]Target, error) {
	if skillsDir != "" {
		return []Target{{Dir: filepath.Join(env.abs(skillsDir), Name), Clients: clients}}, nil
	}
	var out []Target
	index := map[string]int{}
	for _, c := range clients {
		dir, err := SkillsDir(c, scope, env)
		if err != nil {
			return nil, err
		}
		dir = filepath.Join(dir, Name)
		if i, ok := index[dir]; ok {
			out[i].Clients = append(out[i].Clients, c)
			continue
		}
		index[dir] = len(out)
		out = append(out, Target{Dir: dir, Scope: scope, Clients: []Client{c}})
	}
	return out, nil
}

func (e Env) getenv(k string) string {
	if e.Getenv == nil {
		return ""
	}
	return e.Getenv(k)
}

// expandVar resolves $VAR like Python's os.path.expandvars, which Hermes uses:
// an unset variable is left as written.
func (e Env) expandVar(k string) string {
	if v := e.getenv(k); v != "" {
		return v
	}
	return "${" + k + "}"
}

// lookup returns an environment value with surrounding blanks removed.
func (e Env) lookup(k string) string { return strings.TrimSpace(e.getenv(k)) }

func (e Env) inHome(name string) string {
	if e.Home == "" {
		return ""
	}
	return filepath.Join(e.Home, name)
}

// abs anchors a relative path at the working directory.
func (e Env) abs(p string) string {
	if filepath.IsAbs(p) || e.Cwd == "" {
		return filepath.Clean(p)
	}
	return filepath.Join(e.Cwd, p)
}

// expandHome expands a leading ~ the way Hermes does for HERMES_HOME.
func expandHome(p, home string) string {
	if home == "" {
		return p
	}
	if p == "~" {
		return home
	}
	if strings.HasPrefix(p, "~/") {
		return filepath.Join(home, p[2:])
	}
	return p
}
