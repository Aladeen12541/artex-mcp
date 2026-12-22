package skillpack

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func mustFiles(t *testing.T) []File {
	t.Helper()
	files, err := Files()
	if err != nil {
		t.Fatal(err)
	}
	if len(files) < 2 {
		t.Fatalf("embedded skill has %d files", len(files))
	}
	return files
}

func readManifestFile(t *testing.T, dir string) Manifest {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, ManifestName))
	if err != nil {
		t.Fatal(err)
	}
	var m Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func actions(r Result) map[string]Action {
	out := map[string]Action{}
	for _, c := range r.Changes {
		out[c.Path] = c.Action
	}
	return out
}

// assertInstalled checks every embedded file is present, identical and 0644,
// and every directory 0755.
func assertInstalled(t *testing.T, dir string) {
	t.Helper()
	for _, f := range mustFiles(t) {
		p := filepath.Join(dir, filepath.FromSlash(f.Path))
		info, err := os.Lstat(p)
		if err != nil {
			t.Fatalf("%s: %v", f.Path, err)
		}
		if info.Mode() != filePerm {
			t.Errorf("%s mode = %v, want %v", f.Path, info.Mode(), fs.FileMode(filePerm))
		}
		data, _ := os.ReadFile(p)
		if string(data) != string(f.Data) {
			t.Errorf("%s content differs from the embedded file", f.Path)
		}
	}
	for _, d := range []string{dir, filepath.Join(dir, "references")} {
		info, err := os.Stat(d)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != dirPerm {
			t.Errorf("%s mode = %v, want %v", d, info.Mode().Perm(), fs.FileMode(dirPerm))
		}
	}
}

func TestInstallFreshAndIdempotent(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "nested", "skills", Name)
	files := mustFiles(t)

	res, err := Install(dir, []string{"codex"}, Options{Version: "v1.2.3"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Count(Created) != len(files) || res.Manifest != "written" {
		t.Fatalf("first install: %+v", res)
	}
	assertInstalled(t, dir)
	if info, err := os.Stat(filepath.Join(dir, ManifestName)); err != nil || info.Mode() != filePerm {
		t.Fatalf("manifest: %v %v", info, err)
	}
	m := readManifestFile(t, dir)
	if m.Skill != Name || m.Version != "v1.2.3" || !slices.Equal(m.Clients, []string{"codex"}) || len(m.Files) != len(files) {
		t.Fatalf("manifest = %+v", m)
	}
	for _, f := range files {
		if m.Files[f.Path] != Checksum(f.Data) || !strings.HasPrefix(m.Files[f.Path], "sha256:") {
			t.Errorf("manifest checksum for %s = %q", f.Path, m.Files[f.Path])
		}
	}

	again, err := Install(dir, []string{"codex"}, Options{Version: "v1.2.3"})
	if err != nil {
		t.Fatal(err)
	}
	if again.Count(Unchanged) != len(files) || again.Manifest != "unchanged" {
		t.Fatalf("second install should change nothing: %+v", again)
	}
}

func TestInstallRefusesLocalChangesWithoutForce(t *testing.T) {
	dir := filepath.Join(t.TempDir(), Name)
	if _, err := Install(dir, []string{"codex"}, Options{Version: "v1"}); err != nil {
		t.Fatal(err)
	}
	edited := filepath.Join(dir, "SKILL.md")
	if err := os.WriteFile(edited, []byte("my notes\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A file removed locally is restored, but only when the install proceeds.
	gone := filepath.Join(dir, "references", "review.md")
	if err := os.Remove(gone); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(filepath.Join(dir, ManifestName))

	_, err := Install(dir, []string{"codex"}, Options{Version: "v2"})
	var conflict *ConflictError
	if !errors.As(err, &conflict) || !slices.Equal(conflict.Paths, []string{"SKILL.md"}) {
		t.Fatalf("want a conflict on SKILL.md, got %v", err)
	}
	if !strings.Contains(err.Error(), "--force") {
		t.Errorf("conflict error should mention --force: %v", err)
	}
	if data, _ := os.ReadFile(edited); string(data) != "my notes\n" {
		t.Error("refused install overwrote the edited file")
	}
	if _, err := os.Stat(gone); !errors.Is(err, fs.ErrNotExist) {
		t.Error("refused install wrote files")
	}
	if after, _ := os.ReadFile(filepath.Join(dir, ManifestName)); string(after) != string(before) {
		t.Error("refused install rewrote the manifest")
	}

	res, err := Install(dir, []string{"codex"}, Options{Version: "v2", Force: true})
	if err != nil {
		t.Fatal(err)
	}
	got := actions(res)
	if got["SKILL.md"] != Overwritten || got["references/review.md"] != Created || got["references/serving.md"] != Unchanged {
		t.Fatalf("forced install actions = %v", got)
	}
	assertInstalled(t, dir)
	if m := readManifestFile(t, dir); m.Version != "v2" {
		t.Errorf("manifest version = %q, want v2", m.Version)
	}
}

func TestInstallUpgradesUnchangedFilesAndDropsStaleOnes(t *testing.T) {
	dir := filepath.Join(t.TempDir(), Name)
	if _, err := Install(dir, []string{"claude-code"}, Options{Version: "v1"}); err != nil {
		t.Fatal(err)
	}
	// Pretend v1 shipped a different serving.md and an extra file, both untouched since.
	old := []byte("old serving text\n")
	if err := os.WriteFile(filepath.Join(dir, "references", "serving.md"), old, 0o644); err != nil {
		t.Fatal(err)
	}
	stale := []byte("retired reference\n")
	if err := os.WriteFile(filepath.Join(dir, "references", "retired.md"), stale, 0o644); err != nil {
		t.Fatal(err)
	}
	edited := []byte("retired but edited\n")
	if err := os.WriteFile(filepath.Join(dir, "references", "edited.md"), edited, 0o644); err != nil {
		t.Fatal(err)
	}
	m := readManifestFile(t, dir)
	m.Files["references/serving.md"] = Checksum(old)
	m.Files["references/retired.md"] = Checksum(stale)
	m.Files["references/edited.md"] = Checksum([]byte("what v1 wrote\n"))
	m.Files["../outside.md"] = Checksum(stale) // a hostile manifest entry is ignored
	if _, err := writeManifest(dir, m); err != nil {
		t.Fatal(err)
	}

	res, err := Install(dir, []string{"claude-code"}, Options{Version: "v2"})
	if err != nil {
		t.Fatal(err)
	}
	got := actions(res)
	if got["references/serving.md"] != Updated || got["references/retired.md"] != Removed || got["references/edited.md"] != Kept {
		t.Fatalf("upgrade actions = %v", got)
	}
	if _, ok := got["../outside.md"]; ok {
		t.Error("a path outside the skill directory was considered")
	}
	assertInstalled(t, dir)
	if _, err := os.Stat(filepath.Join(dir, "references", "retired.md")); !errors.Is(err, fs.ErrNotExist) {
		t.Error("stale file was not removed")
	}
	if data, _ := os.ReadFile(filepath.Join(dir, "references", "edited.md")); string(data) != string(edited) {
		t.Error("an edited stale file was touched")
	}
	if m := readManifestFile(t, dir); len(m.Files) != len(mustFiles(t)) {
		t.Errorf("manifest should list only the current files, has %d", len(m.Files))
	}
}

func TestInstallRefusesForeignFiles(t *testing.T) {
	dir := filepath.Join(t.TempDir(), Name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("someone else's skill\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var conflict *ConflictError
	if _, err := Install(dir, nil, Options{}); !errors.As(err, &conflict) {
		t.Fatalf("want a conflict for a file artex-mcp did not write, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, ManifestName)); !errors.Is(err, fs.ErrNotExist) {
		t.Error("refused install wrote a manifest")
	}
}

func TestInstallRefusesSymlinks(t *testing.T) {
	root := t.TempDir()
	elsewhere := filepath.Join(root, "elsewhere")
	if err := os.MkdirAll(elsewhere, 0o755); err != nil {
		t.Fatal(err)
	}

	linked := filepath.Join(root, "skills", Name)
	if err := os.MkdirAll(filepath.Dir(linked), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, linked); err != nil {
		t.Fatal(err)
	}
	if _, err := Install(linked, nil, Options{Force: true}); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("install through a symlinked skill directory: %v", err)
	}
	if _, err := Uninstall(linked, nil, Options{Force: true}); err == nil {
		t.Fatal("uninstall through a symlinked skill directory should fail")
	}

	dir := filepath.Join(root, "other", Name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, filepath.Join(dir, "references")); err != nil {
		t.Fatal(err)
	}
	if _, err := Install(dir, nil, Options{Force: true}); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("install through a symlinked subdirectory: %v", err)
	}
	if entries, _ := os.ReadDir(elsewhere); len(entries) != 0 {
		t.Errorf("files were written through a symlink: %v", entries)
	}

	// A symlinked file is a conflict; forcing replaces the link, not its target.
	dir2 := filepath.Join(root, "third", Name)
	if err := os.MkdirAll(dir2, 0o755); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(elsewhere, "target.md")
	if err := os.WriteFile(target, []byte("keep me\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(dir2, "SKILL.md")); err != nil {
		t.Fatal(err)
	}
	var conflict *ConflictError
	if _, err := Install(dir2, nil, Options{}); !errors.As(err, &conflict) {
		t.Fatalf("want a conflict on a symlinked file, got %v", err)
	}
	if _, err := Install(dir2, nil, Options{Force: true}); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(target); string(data) != "keep me\n" {
		t.Error("forced install wrote through a symlinked file")
	}
	assertInstalled(t, dir2)
}

func TestUninstall(t *testing.T) {
	parent := filepath.Join(t.TempDir(), "skills")
	dir := filepath.Join(parent, Name)
	if _, err := Install(dir, []string{"hermes"}, Options{Version: "v1"}); err != nil {
		t.Fatal(err)
	}
	res, err := Uninstall(dir, []string{"hermes"}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Count(Removed) != len(mustFiles(t)) || res.Manifest != "removed" {
		t.Fatalf("uninstall: %+v", res)
	}
	if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
		t.Error("skill directory left behind")
	}
	if _, err := os.Stat(parent); err != nil {
		t.Error("uninstall removed the parent skills directory")
	}

	again, err := Uninstall(dir, []string{"hermes"}, Options{})
	if err != nil || !again.NotInstalled {
		t.Fatalf("second uninstall: %+v %v", again, err)
	}
}

func TestUninstallKeepsChangedAndForeignFiles(t *testing.T) {
	dir := filepath.Join(t.TempDir(), Name)
	if _, err := Install(dir, []string{"codex"}, Options{Version: "v1"}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "references", "operate.md"), []byte("edited\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "notes.md"), []byte("mine\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := Uninstall(dir, nil, Options{})
	if err != nil {
		t.Fatal(err)
	}
	got := actions(res)
	if got["references/operate.md"] != Kept || got["SKILL.md"] != Removed || res.Manifest != "kept" {
		t.Fatalf("uninstall actions = %v, manifest %q", got, res.Manifest)
	}
	if _, ok := got["notes.md"]; ok {
		t.Error("uninstall considered a file artex-mcp never wrote")
	}
	if m := readManifestFile(t, dir); len(m.Files) != 1 || m.Files["references/operate.md"] == "" {
		t.Errorf("kept manifest = %+v", m)
	}

	forced, err := Uninstall(dir, nil, Options{Force: true})
	if err != nil {
		t.Fatal(err)
	}
	if actions(forced)["references/operate.md"] != Removed || forced.Manifest != "removed" {
		t.Fatalf("forced uninstall: %+v", forced)
	}
	if data, err := os.ReadFile(filepath.Join(dir, "notes.md")); err != nil || string(data) != "mine\n" {
		t.Error("a file artex-mcp never wrote was removed")
	}
	if _, err := os.Stat(filepath.Join(dir, "references")); !errors.Is(err, fs.ErrNotExist) {
		t.Error("the emptied references directory was left behind")
	}
}

func TestUninstallWithoutManifestRemovesNothing(t *testing.T) {
	dir := filepath.Join(t.TempDir(), Name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("hand-made\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Uninstall(dir, nil, Options{Force: true}); err == nil || !strings.Contains(err.Error(), ManifestName) {
		t.Fatalf("want a missing-manifest error, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "SKILL.md")); err != nil {
		t.Error("uninstall removed a file without a manifest")
	}
}

func TestSharedDirectoryKeepsFilesForRemainingClients(t *testing.T) {
	dir := filepath.Join(t.TempDir(), ".agents", "skills", Name)
	if _, err := Install(dir, []string{"codex"}, Options{Version: "v1"}); err != nil {
		t.Fatal(err)
	}
	res, err := Install(dir, []string{"hermes"}, Options{Version: "v1"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(res.Clients, []string{"codex", "hermes"}) || res.Manifest != "written" {
		t.Fatalf("second client: %+v", res)
	}

	res, err = Uninstall(dir, []string{"codex"}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Changes) != 0 || !slices.Equal(res.Clients, []string{"hermes"}) {
		t.Fatalf("uninstalling one of two clients: %+v", res)
	}
	assertInstalled(t, dir)

	res, err = Uninstall(dir, []string{"hermes"}, Options{})
	if err != nil || res.Manifest != "removed" {
		t.Fatalf("uninstalling the last client: %+v %v", res, err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
		t.Error("skill directory left behind")
	}
}

func TestInvalidManifestIsAnError(t *testing.T) {
	dir := filepath.Join(t.TempDir(), Name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ManifestName), []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Install(dir, nil, Options{}); err == nil {
		t.Error("install accepted a broken manifest")
	}
	if _, err := Uninstall(dir, nil, Options{}); err == nil {
		t.Error("uninstall accepted a broken manifest")
	}
}

func TestExportSkill(t *testing.T) {
	out := t.TempDir()
	res, err := Export(out, FormatSkill, "", Options{Version: "v1"})
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(out, Name)
	if res.Dir != dir || res.Count(Created) != len(mustFiles(t)) {
		t.Fatalf("export: %+v", res)
	}
	assertInstalled(t, dir)
	if _, err := os.Stat(filepath.Join(dir, ManifestName)); !errors.Is(err, fs.ErrNotExist) {
		t.Error("export wrote an install manifest")
	}
	again, err := Export(out, FormatSkill, "", Options{Version: "v1"})
	if err != nil || again.Count(Unchanged) != len(mustFiles(t)) {
		t.Fatalf("re-export: %+v %v", again, err)
	}
}

func TestExportClaudePlugin(t *testing.T) {
	out := t.TempDir()
	res, err := Export(out, FormatClaudePlugin, "", Options{Version: "v1.4.0"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Dir != out || res.Count(Created) != len(mustFiles(t))+2 {
		t.Fatalf("plugin export: %+v", res)
	}
	assertInstalled(t, filepath.Join(out, "skills", Name))

	var plugin struct {
		Name        string `json:"name"`
		Version     string `json:"version"`
		Description string `json:"description"`
	}
	data, err := os.ReadFile(filepath.Join(out, ".claude-plugin", "plugin.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &plugin); err != nil {
		t.Fatal(err)
	}
	if plugin.Name != Name || plugin.Version != "1.4.0" || plugin.Description == "" {
		t.Errorf("plugin.json = %+v", plugin)
	}

	var mcp struct {
		MCPServers map[string]struct {
			Type    string            `json:"type"`
			URL     string            `json:"url"`
			Headers map[string]string `json:"headers"`
		} `json:"mcpServers"`
	}
	data, err = os.ReadFile(filepath.Join(out, ".mcp.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &mcp); err != nil {
		t.Fatal(err)
	}
	srv, ok := mcp.MCPServers[Name]
	if !ok || len(mcp.MCPServers) != 1 {
		t.Fatalf(".mcp.json servers = %v", mcp.MCPServers)
	}
	if srv.Type != "http" || srv.URL != "http://127.0.0.1:8795/mcp" || srv.Headers["Authorization"] != "Bearer ${ARTEX_MCP_TOKEN}" {
		t.Errorf(".mcp.json artex = %+v", srv)
	}

	// A custom URL, then local edits: refused without --force.
	if _, err := Export(out, FormatClaudePlugin, "https://artex.example.test/mcp", Options{Version: "v1.4.0"}); err == nil {
		t.Error("re-export with a different URL should conflict with the existing .mcp.json")
	}
	res, err = Export(out, FormatClaudePlugin, "https://artex.example.test/mcp", Options{Version: "v1.4.0", Force: true})
	if err != nil || actions(res)[".mcp.json"] != Overwritten {
		t.Fatalf("forced re-export: %+v %v", res, err)
	}
	if data, _ := os.ReadFile(filepath.Join(out, ".mcp.json")); !strings.Contains(string(data), "https://artex.example.test/mcp") {
		t.Error("forced re-export kept the old URL")
	}
}

func TestExportUnknownFormat(t *testing.T) {
	if _, err := Export(t.TempDir(), "zip", "", Options{}); err == nil {
		t.Fatal("unknown format accepted")
	}
}

func TestPluginVersion(t *testing.T) {
	for in, want := range map[string]string{"v1.2.3": "1.2.3", "1.2.3": "1.2.3", "dev": "0.0.0-dev", "": "0.0.0-dev", "v0.3.0-rc1": "0.3.0-rc1"} {
		if got := pluginVersion(in); got != want {
			t.Errorf("pluginVersion(%q) = %q, want %q", in, got, want)
		}
	}
}
