package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"artex-mcp/internal/skillpack"
)

const skillUsage = `artex-mcp skill: install the agent skill that ships in this binary.

  artex-mcp skill install   --client claude-code|codex|hermes|all [--scope user|project] [--force]
  artex-mcp skill install   --dir DIR [--client ...] [--force]
  artex-mcp skill uninstall (same flags as install)
  artex-mcp skill export    --out DIR [--format skill|claude-plugin] [--mcp-url URL] [--force]

Where install writes the skill (directory "artex"):
  claude-code  user: $CLAUDE_CONFIG_DIR/skills, else ~/.claude/skills    project: <root>/.claude/skills
  codex        user: $CODEX_HOME/skills, else ~/.codex/skills             project: <root>/.agents/skills
  hermes       user: $HERMES_HOME/skills, else ~/.hermes/skills           project: <root>/.agents/skills
<root> is the nearest enclosing git checkout, else the working directory.
--dir DIR writes DIR/artex instead and replaces --scope.

Install records a SHA-256 per file in .artex-mcp-manifest.json. It replaces
only files it wrote that are unchanged since, and refuses to overwrite other
files without --force. Uninstall removes only files whose checksum matches,
unless --force. Both are safe to repeat.

Export writes DIR/artex (format skill), or a Claude Code plugin rooted at DIR
(format claude-plugin): .claude-plugin/plugin.json, skills/artex and .mcp.json
pointing at --mcp-url (default ` + skillpack.DefaultMCPURL + `) with the header
"Authorization: Bearer ${ARTEX_MCP_TOKEN}". Load it with: claude --plugin-dir DIR
`

func runSkill(args []string) error {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, skillUsage)
		return errors.New("skill needs a subcommand: install|uninstall|export")
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "install":
		return skillInstall(rest, false)
	case "uninstall":
		return skillInstall(rest, true)
	case "export":
		return skillExport(rest)
	case "help", "-h", "--help":
		fmt.Print(skillUsage)
		return nil
	default:
		return fmt.Errorf("unknown skill subcommand %q (use install, uninstall or export)", sub)
	}
}

func skillInstall(args []string, remove bool) error {
	name := "skill install"
	if remove {
		name = "skill uninstall"
	}
	fs := newFlagSet(name)
	client := fs.String("client", "", "claude-code, codex, hermes or all (required unless --dir)")
	scope := fs.String("scope", string(skillpack.User), "user or project")
	dir := fs.String("dir", "", "skills directory to use instead of the client's; the skill goes in DIR/artex")
	force := fs.Bool("force", false, "overwrite (install) or remove (uninstall) files that changed since artex-mcp wrote them")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("%s: unexpected argument %q", name, fs.Arg(0))
	}
	var clients []skillpack.Client
	switch {
	case *client != "":
		cs, err := skillpack.ParseClients(*client)
		if err != nil {
			return err
		}
		clients = cs
	case *dir == "":
		return fmt.Errorf("%s needs --client claude-code|codex|hermes|all (or --dir DIR)", name)
	}
	sc, err := skillpack.ParseScope(*scope)
	if err != nil {
		return err
	}
	if *dir != "" && flagSet(fs, "scope") {
		return errors.New("--dir replaces --scope: pass one of them")
	}
	env, err := skillpack.OSEnv()
	if err != nil {
		return err
	}
	targets, err := skillpack.Targets(clients, sc, *dir, env)
	if err != nil {
		return err
	}

	opts := skillpack.Options{Version: version, Force: *force}
	var failed []error
	for _, t := range targets {
		names := clientNames(t.Clients)
		head := t.Dir
		if t.Scope != "" {
			head = fmt.Sprintf("%s (%s scope): %s", strings.Join(names, ", "), t.Scope, t.Dir)
		}
		var res skillpack.Result
		if remove {
			res, err = skillpack.Uninstall(t.Dir, names, opts)
		} else {
			res, err = skillpack.Install(t.Dir, names, opts)
		}
		if err != nil {
			fmt.Printf("%s: failed\n", head)
			failed = append(failed, err)
			continue
		}
		fmt.Printf("%s: %s\n", head, summarize(res))
		if remove && len(res.Changes) == 0 && len(res.Clients) > 0 {
			fmt.Printf("  files left in place: the directory is still used by %s\n", strings.Join(res.Clients, ", "))
		}
		if remove && res.Count(skillpack.Kept) > 0 {
			failed = append(failed, fmt.Errorf("%s: %d file(s) kept because they changed since artex-mcp wrote them; pass --force to remove them", t.Dir, res.Count(skillpack.Kept)))
		}
		if !remove && t.Scope == skillpack.Project && containsClient(t.Clients, skillpack.Hermes) {
			// Hermes reads <git root>/.agents/skills only for a trusted root,
			// and never treats the home directory as a project.
			root, ok := skillpack.GitRoot(env.Cwd)
			if ok && filepath.Clean(root) != filepath.Clean(env.Home) {
				fmt.Printf("  Hermes loads project skills only from a trusted checkout: run `hermes skills trust %s` once.\n", root)
			} else {
				fmt.Printf("  Hermes loads project skills only inside a git checkout other than your home directory, so it will not see this copy.\n")
			}
		}
	}
	return errors.Join(failed...)
}

func skillExport(args []string) error {
	fs := newFlagSet("skill export")
	out := fs.String("out", "", "output directory (required)")
	format := fs.String("format", skillpack.FormatSkill, "skill or claude-plugin")
	mcpURL := fs.String("mcp-url", skillpack.DefaultMCPURL, "artex-mcp MCP endpoint written into the plugin's .mcp.json")
	force := fs.Bool("force", false, "overwrite existing files that differ")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("skill export: unexpected argument %q", fs.Arg(0))
	}
	if *out == "" {
		return errors.New("skill export needs --out DIR")
	}
	if *format != skillpack.FormatClaudePlugin && flagSet(fs, "mcp-url") {
		return errors.New("--mcp-url applies only to --format claude-plugin")
	}
	res, err := skillpack.Export(*out, *format, *mcpURL, skillpack.Options{Version: version, Force: *force})
	if err != nil {
		return err
	}
	fmt.Printf("%s: %s\n", res.Dir, summarize(res))
	if *format == skillpack.FormatClaudePlugin {
		fmt.Printf("Set ARTEX_MCP_TOKEN, then load it with: claude --plugin-dir %s\n", res.Dir)
	}
	return nil
}

// summarize renders a result as "5 created, 1 unchanged, manifest written".
func summarize(r skillpack.Result) string {
	if r.NotInstalled {
		return "not installed"
	}
	var parts []string
	for _, a := range []skillpack.Action{skillpack.Created, skillpack.Updated, skillpack.Overwritten, skillpack.Unchanged, skillpack.Removed, skillpack.Kept} {
		if n := r.Count(a); n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", n, a))
		}
	}
	if r.Manifest != "" {
		parts = append(parts, "manifest "+r.Manifest)
	}
	if len(parts) == 0 {
		return "nothing to do"
	}
	return strings.Join(parts, ", ")
}

func clientNames(cs []skillpack.Client) []string {
	out := make([]string, len(cs))
	for i, c := range cs {
		out[i] = string(c)
	}
	return out
}

func containsClient(cs []skillpack.Client, c skillpack.Client) bool {
	for _, x := range cs {
		if x == c {
			return true
		}
	}
	return false
}

// flagSet reports whether the named flag was given on the command line.
func flagSet(fs *flag.FlagSet, name string) bool {
	set := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == name {
			set = true
		}
	})
	return set
}
