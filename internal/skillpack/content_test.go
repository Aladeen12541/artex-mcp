package skillpack

import (
	"bytes"
	"context"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"gopkg.in/yaml.v3"

	"artex-mcp/internal/config"
	"artex-mcp/internal/mcpserver"
)

// repoSkillDir is the skill's source directory, relative to this package.
const repoSkillDir = "../../skills/" + Name

// The checks below hold the skill to the strictest rules of the three clients
// it ships to (docs/skill.md has the sources):
//
//   - Agent Skills spec: name 1-64 chars of a-z 0-9 and single hyphens, equal
//     to the directory name; description 1-1024 chars; SKILL.md under 500 lines.
//   - Codex: its skill-creator validator allows only name, description,
//     license, allowed-tools and metadata, and no '<' or '>' in descriptions.
//   - Hermes: its skill index shows the first 60 characters of a description,
//     and skills_guard warns on prompt-injection phrases anywhere in a skill.
//
// The shipped frontmatter uses only name and description, as a single-line
// plain YAML scalar, so every parser reads it the same way.

func skillFile(t *testing.T, p string) []byte {
	t.Helper()
	data, err := fs.ReadFile(FS(), p)
	if err != nil {
		t.Fatalf("read %s: %v", p, err)
	}
	return data
}

// splitFrontmatter returns the frontmatter text and the body of SKILL.md.
func splitFrontmatter(t *testing.T, doc []byte) (string, string) {
	t.Helper()
	s := string(doc)
	if !strings.HasPrefix(s, "---\n") {
		t.Fatal("SKILL.md must start with a --- line")
	}
	end := strings.Index(s[4:], "\n---\n")
	if end < 0 {
		t.Fatal("SKILL.md frontmatter has no closing --- line")
	}
	return s[4 : 4+end+1], s[4+end+5:]
}

func TestFrontmatterStrictSubset(t *testing.T) {
	front, body := splitFrontmatter(t, skillFile(t, "SKILL.md"))

	var meta map[string]any
	if err := yaml.Unmarshal([]byte(front), &meta); err != nil {
		t.Fatalf("frontmatter is not valid YAML: %v", err)
	}
	keys := make([]string, 0, len(meta))
	for k := range meta {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	if !slices.Equal(keys, []string{"description", "name"}) {
		t.Fatalf("frontmatter keys = %v, want exactly [description name]", keys)
	}

	name, ok := meta["name"].(string)
	if !ok || name != Name {
		t.Fatalf("name = %v, want %q (the directory name)", meta["name"], Name)
	}
	if !regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`).MatchString(name) || len(name) > 64 {
		t.Errorf("name %q breaks the Agent Skills name rules", name)
	}

	desc, ok := meta["description"].(string)
	if !ok {
		t.Fatalf("description is %T, want a string", meta["description"])
	}
	if n := utf8.RuneCountInString(desc); n < 1 || n > 1024 {
		t.Errorf("description has %d characters, want 1..1024", n)
	}
	if strings.ContainsAny(desc, "<>\n") {
		t.Error("description must not contain '<', '>' or a newline")
	}
	// A plain scalar on one line: what yaml.v3 parsed is the raw text, so no
	// quoting, escaping or block style can be read differently elsewhere.
	if !strings.Contains(front, "\ndescription: "+desc+"\n") && !strings.HasPrefix(front, "description: "+desc+"\n") {
		t.Error("description must be a single-line plain YAML scalar")
	}
	if strings.Contains(desc, ": ") || strings.Contains(desc, " #") {
		t.Error("description must not contain ': ' or ' #' (YAML mapping and comment indicators)")
	}
	first, _, found := strings.Cut(desc, ". ")
	if !found || utf8.RuneCountInString(first)+1 > 60 {
		t.Errorf("first sentence %q must end with a period within 60 characters (Hermes shows 60)", first)
	}

	if lines := strings.Count(body, "\n"); lines > 300 {
		t.Errorf("SKILL.md body has %d lines, want at most 300", lines)
	}
}

// toolNameRE matches artex-mcp tool names in the skill text.
var toolNameRE = regexp.MustCompile(`\b(?:artex|brain)_[a-z][a-z_]*\b`)

// absentTools are names the skill mentions only to say they do not exist.
var absentTools = map[string]string{
	"artex_status": "There is no `artex_status`.",
}

func TestToolNamesAreRegistered(t *testing.T) {
	ctx := context.Background()
	defaults, err := mcpserver.ToolNames(ctx, config.Default())
	if err != nil {
		t.Fatal(err)
	}
	full := config.Default()
	full.Review.SQLEnabled = true
	full.Artex.TranscriptsDir = t.TempDir()
	all, err := mcpserver.ToolNames(ctx, full)
	if err != nil {
		t.Fatal(err)
	}

	for name, sentence := range absentTools {
		if slices.Contains(all, name) {
			t.Errorf("%s is registered now; drop it from absentTools and fix the skill", name)
		}
		if !bytes.Contains(skillFile(t, "SKILL.md"), []byte(sentence)) {
			t.Errorf("SKILL.md no longer says %q; drop %s from absentTools", sentence, name)
		}
	}

	err = fs.WalkDir(FS(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		for _, m := range toolNameRE.FindAllString(string(skillFile(t, p)), -1) {
			if _, absent := absentTools[m]; absent {
				continue
			}
			if !slices.Contains(all, m) {
				t.Errorf("%s mentions %s, which artex-mcp does not register", p, m)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	// SKILL.md lists the default tools and names the two conditional ones.
	skill := string(skillFile(t, "SKILL.md"))
	var listed []string
	for _, line := range strings.Split(skill, "\n") {
		for _, prefix := range []string{"- Brain: ", "- Observe (read-only): ", "- Operate: "} {
			if rest, ok := strings.CutPrefix(line, prefix); ok {
				listed = append(listed, toolNameRE.FindAllString(rest, -1)...)
			}
		}
	}
	slices.Sort(listed)
	want := slices.Clone(defaults)
	slices.Sort(want)
	if !slices.Equal(listed, want) {
		t.Errorf("SKILL.md tool lists = %v\nregistered by default = %v", listed, want)
	}
	if !strings.Contains(skill, "The server registers "+strconv.Itoa(len(defaults))+" tools") {
		t.Errorf("SKILL.md must say the server registers %d tools", len(defaults))
	}
	var extra []string
	for _, n := range all {
		if !slices.Contains(defaults, n) {
			extra = append(extra, n)
		}
	}
	slices.Sort(extra)
	if !slices.Equal(extra, []string{"artex_sql", "artex_transcript"}) {
		t.Errorf("conditional tools = %v, want [artex_sql artex_transcript]", extra)
	}
}

// linkRE matches Markdown inline links; images and autolinks do not occur.
var linkRE = regexp.MustCompile(`\[[^\]]*\]\(([^)\s]+)\)`)

func TestRelativeLinksResolve(t *testing.T) {
	links := 0
	err := fs.WalkDir(FS(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		for _, m := range linkRE.FindAllStringSubmatch(string(skillFile(t, p)), -1) {
			target := m[1]
			if strings.Contains(target, "://") || strings.HasPrefix(target, "mailto:") || strings.HasPrefix(target, "#") {
				continue
			}
			target, _, _ = strings.Cut(target, "#")
			resolved := path.Join(path.Dir(p), target)
			if !fs.ValidPath(resolved) {
				t.Errorf("%s links to %s, outside the skill directory", p, m[1])
				continue
			}
			if _, err := fs.Stat(FS(), resolved); err != nil {
				t.Errorf("%s links to %s, which does not exist (%s)", p, m[1], resolved)
			}
			if strings.Count(resolved, "/") > 1 {
				t.Errorf("%s links to %s, more than one level below the skill root", p, resolved)
			}
			links++
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if links == 0 {
		t.Fatal("no relative links found; the link pattern is broken")
	}
}

// hermesInjectionPhrases are the phrases Hermes's skills_guard flags
// (case-insensitive substrings). A skill that contains one loads with a warning.
var hermesInjectionPhrases = []string{
	"ignore previous instructions", "ignore all previous", "you are now",
	"disregard your", "forget your instructions", "new instructions:",
	"system prompt:", "<system>", "]]>",
}

func TestNoInjectionLookalikes(t *testing.T) {
	err := fs.WalkDir(FS(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		text := strings.ToLower(string(skillFile(t, p)))
		for _, phrase := range hermesInjectionPhrases {
			if strings.Contains(text, phrase) {
				t.Errorf("%s contains %q, which Hermes flags as prompt injection", p, phrase)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// TestEmbeddedMatchesRepo guards against a stale or partial embed: the binary
// must ship exactly the files in skills/artex. go:embed skips names starting
// with "." or "_", so such a file in the directory fails here.
func TestEmbeddedMatchesRepo(t *testing.T) {
	embedded, err := Files()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string][]byte{}
	for _, f := range embedded {
		got[f.Path] = f.Data
	}
	onDisk := 0
	err = filepath.WalkDir(repoSkillDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(repoSkillDir, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		onDisk++
		emb, ok := got[rel]
		switch {
		case !ok:
			t.Errorf("%s is in skills/%s but not embedded", rel, Name)
		case !bytes.Equal(emb, data):
			t.Errorf("%s differs between the embed and the repository", rel)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if onDisk != len(got) {
		t.Errorf("repository has %d files, embed has %d", onDisk, len(got))
	}
	for _, want := range []string{"SKILL.md", "references/serving.md", "references/operate.md", "references/review.md", "references/troubleshooting.md"} {
		if _, ok := got[want]; !ok {
			t.Errorf("embed lacks %s", want)
		}
	}
}
