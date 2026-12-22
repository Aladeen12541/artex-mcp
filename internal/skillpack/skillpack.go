// Package skillpack installs, removes and exports the agent skill that ships
// inside the artex-mcp binary (the skills/artex directory, embedded with
// go:embed). One skill directory serves Claude Code, Codex and Hermes
// unchanged; see docs/skill.md for the format facts behind that.
//
// Install writes a manifest (ManifestName) into the skill directory with the
// artex-mcp version, the clients served and a SHA-256 checksum per file. A
// later install replaces only files whose checksum still matches the manifest
// and refuses to overwrite anything else unless forced; uninstall removes only
// files whose checksum matches. Files are written 0644 and directories created
// 0755, each file atomically (temporary file + rename).
package skillpack

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"artex-mcp/skills"
)

// Name is the skill's name and its directory name in every client.
const Name = "artex"

// ManifestName is the manifest file install writes into the skill directory.
const ManifestName = ".artex-mcp-manifest.json"

const (
	filePerm = 0o644
	dirPerm  = 0o755
)

// File is one file of the skill.
type File struct {
	Path string // slash-separated, relative to the skill directory
	Data []byte
}

// FS returns the embedded skill directory.
func FS() fs.FS {
	sub, err := fs.Sub(skills.Files, Name)
	if err != nil {
		panic(err) // the embed pattern guarantees the directory
	}
	return sub
}

// Files returns the skill's files sorted by path.
func Files() ([]File, error) {
	var out []File
	err := fs.WalkDir(FS(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := fs.ReadFile(FS(), p)
		if err != nil {
			return err
		}
		out = append(out, File{Path: p, Data: data})
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

// Manifest records what install wrote into a skill directory.
type Manifest struct {
	Skill   string            `json:"skill"`
	Version string            `json:"version"`
	Clients []string          `json:"clients"`
	Files   map[string]string `json:"files"` // path → "sha256:<hex>"
}

// Checksum returns the manifest form of data's SHA-256.
func Checksum(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// Options tune Install, Uninstall and Export.
type Options struct {
	// Version is the artex-mcp version recorded in the manifest and the plugin.
	Version string
	// Force overwrites (install, export) or removes (uninstall) files that
	// were changed locally or not written by artex-mcp.
	Force bool
}

// Action is what happened to one file.
type Action string

// The file actions.
const (
	Created     Action = "created"
	Updated     Action = "updated"     // replaced an unchanged file of an earlier install
	Unchanged   Action = "unchanged"   // already identical
	Overwritten Action = "overwritten" // replaced a changed or foreign file (forced)
	Removed     Action = "removed"
	Kept        Action = "kept" // left in place: changed locally
)

// Change is one file's outcome.
type Change struct {
	Path   string
	Action Action
}

// Result reports one directory's outcome.
type Result struct {
	Dir     string
	Clients []string // clients the manifest lists afterwards
	Changes []Change
	// Manifest is "written", "unchanged", "removed" or "kept"; empty when
	// the operation has no manifest (export, or nothing installed).
	Manifest string
	// NotInstalled is set by Uninstall when the directory does not exist.
	NotInstalled bool
}

// Count returns how many changes have action a.
func (r Result) Count(a Action) int {
	n := 0
	for _, c := range r.Changes {
		if c.Action == a {
			n++
		}
	}
	return n
}

// ConflictError lists files that would be overwritten although artex-mcp did
// not write them, or they changed since it did.
type ConflictError struct {
	Dir   string
	Paths []string
}

func (e *ConflictError) Error() string {
	return fmt.Sprintf("%s: %d file(s) changed since artex-mcp wrote them, or were not written by it: %s; nothing was written (pass --force to overwrite them)",
		e.Dir, len(e.Paths), strings.Join(e.Paths, ", "))
}

// Install writes the skill into dir (the skill directory itself, …/artex) for
// the given clients and records them in the manifest.
func Install(dir string, clients []string, opts Options) (Result, error) {
	files, err := Files()
	if err != nil {
		return Result{}, err
	}
	res := Result{Dir: dir}
	if err := checkDirs(dir, files); err != nil {
		return res, err
	}
	old, hasOld, err := readManifest(dir)
	if err != nil {
		return res, err
	}

	// Plan every file before touching the disk.
	type step struct {
		file   File
		action Action
	}
	var plan []step
	var conflicts []string
	for _, f := range files {
		cur, exists, regular, err := readExisting(filepath.Join(dir, filepath.FromSlash(f.Path)))
		if err != nil {
			return res, err
		}
		switch {
		case !exists:
			plan = append(plan, step{f, Created})
		case regular && bytes.Equal(cur, f.Data):
			plan = append(plan, step{f, Unchanged})
		case regular && hasOld && old.Files[f.Path] == Checksum(cur):
			plan = append(plan, step{f, Updated})
		default:
			conflicts = append(conflicts, f.Path)
			plan = append(plan, step{f, Overwritten})
		}
	}
	// Files an earlier install wrote that this version no longer has.
	var stale []string
	var keptStale []Change
	if hasOld {
		for _, p := range sortedKeys(old.Files) {
			if hasFile(files, p) || !safeRel(p) {
				continue
			}
			cur, exists, regular, err := readExisting(filepath.Join(dir, filepath.FromSlash(p)))
			if err != nil {
				return res, err
			}
			switch {
			case !exists:
			case regular && Checksum(cur) == old.Files[p]:
				stale = append(stale, p)
			default:
				keptStale = append(keptStale, Change{p, Kept})
			}
		}
	}
	if len(conflicts) > 0 && !opts.Force {
		return res, &ConflictError{Dir: dir, Paths: conflicts}
	}

	for _, s := range plan {
		if s.action != Unchanged {
			if err := writeFile(dir, s.file.Path, s.file.Data); err != nil {
				return res, err
			}
		}
		res.Changes = append(res.Changes, Change{s.file.Path, s.action})
	}
	for _, p := range stale {
		if err := os.Remove(filepath.Join(dir, filepath.FromSlash(p))); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return res, err
		}
		removeEmptyParents(dir, p)
		res.Changes = append(res.Changes, Change{p, Removed})
	}
	res.Changes = append(res.Changes, keptStale...)

	m := Manifest{Skill: Name, Version: opts.Version, Clients: mergeClients(old.Clients, clients), Files: map[string]string{}}
	for _, f := range files {
		m.Files[f.Path] = Checksum(f.Data)
	}
	written, err := writeManifest(dir, m)
	if err != nil {
		return res, err
	}
	res.Manifest = "unchanged"
	if written {
		res.Manifest = "written"
	}
	res.Clients = m.Clients
	return res, nil
}

// Uninstall removes the given clients from the skill directory dir. Files are
// removed once no client remains (all clients when clients is empty), and
// only files whose checksum matches the manifest unless opts.Force. A missing
// directory is not an error; a directory without a manifest is left alone.
func Uninstall(dir string, clients []string, opts Options) (Result, error) {
	res := Result{Dir: dir}
	info, err := os.Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		res.NotInstalled = true
		return res, nil
	}
	if err != nil {
		return res, err
	}
	if !info.IsDir() || info.Mode()&fs.ModeSymlink != 0 {
		return res, fmt.Errorf("%s is not a plain directory (a symlink or a file); artex-mcp will not remove anything through it", dir)
	}
	m, has, err := readManifest(dir)
	if err != nil {
		return res, err
	}
	if !has {
		return res, fmt.Errorf("%s has no %s, so artex-mcp did not install it; nothing was removed", dir, ManifestName)
	}

	remaining := []string{}
	if len(clients) > 0 {
		for _, c := range m.Clients {
			if !slices.Contains(clients, c) {
				remaining = append(remaining, c)
			}
		}
	}
	if len(remaining) > 0 {
		// Another client still uses this directory: only drop ours.
		m.Clients = remaining
		written, err := writeManifest(dir, m)
		if err != nil {
			return res, err
		}
		res.Manifest = "unchanged"
		if written {
			res.Manifest = "written"
		}
		res.Clients = remaining
		return res, nil
	}

	kept := map[string]string{}
	for _, p := range sortedKeys(m.Files) {
		if !safeRel(p) {
			continue
		}
		full := filepath.Join(dir, filepath.FromSlash(p))
		cur, exists, regular, err := readExisting(full)
		if err != nil {
			return res, err
		}
		if !exists {
			continue
		}
		if !opts.Force && (!regular || Checksum(cur) != m.Files[p]) {
			kept[p] = m.Files[p]
			res.Changes = append(res.Changes, Change{p, Kept})
			continue
		}
		if err := os.Remove(full); err != nil {
			return res, err
		}
		removeEmptyParents(dir, p)
		res.Changes = append(res.Changes, Change{p, Removed})
	}
	if len(kept) > 0 {
		// Keep a manifest for what is left, so a forced uninstall finds it.
		m.Clients, m.Files = []string{}, kept
		if _, err := writeManifest(dir, m); err != nil {
			return res, err
		}
		res.Manifest = "kept"
		res.Clients = m.Clients
		return res, nil
	}
	if err := os.Remove(filepath.Join(dir, ManifestName)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return res, err
	}
	res.Manifest = "removed"
	_ = os.Remove(dir) // only succeeds when empty; anything not ours stays
	return res, nil
}

// Formats are the export formats.
const (
	FormatSkill        = "skill"
	FormatClaudePlugin = "claude-plugin"
)

// DefaultMCPURL is the artex-mcp endpoint the Claude plugin points at.
const DefaultMCPURL = "http://127.0.0.1:8795/mcp"

// Export writes the skill to outDir: as outDir/artex for FormatSkill, or as a
// Claude Code plugin rooted at outDir for FormatClaudePlugin (manifest
// .claude-plugin/plugin.json, the skill under skills/artex, and .mcp.json
// pointing at mcpURL with an Authorization header that Claude Code expands
// from ARTEX_MCP_TOKEN). Existing files that differ are a conflict unless
// opts.Force. No install manifest is written.
func Export(outDir, format, mcpURL string, opts Options) (Result, error) {
	files, err := Files()
	if err != nil {
		return Result{}, err
	}
	var root string
	var tree []File
	switch format {
	case FormatSkill:
		root, tree = filepath.Join(outDir, Name), files
	case FormatClaudePlugin:
		root = outDir
		if mcpURL == "" {
			mcpURL = DefaultMCPURL
		}
		gen, err := pluginFiles(mcpURL, opts.Version)
		if err != nil {
			return Result{}, err
		}
		tree = gen
		for _, f := range files {
			tree = append(tree, File{Path: path.Join("skills", Name, f.Path), Data: f.Data})
		}
	default:
		return Result{}, fmt.Errorf("unknown format %q (use %s or %s)", format, FormatSkill, FormatClaudePlugin)
	}

	res := Result{Dir: root}
	if err := checkDirs(root, tree); err != nil {
		return res, err
	}
	var conflicts []string
	actions := make([]Action, len(tree))
	for i, f := range tree {
		cur, exists, regular, err := readExisting(filepath.Join(root, filepath.FromSlash(f.Path)))
		if err != nil {
			return res, err
		}
		switch {
		case !exists:
			actions[i] = Created
		case regular && bytes.Equal(cur, f.Data):
			actions[i] = Unchanged
		default:
			actions[i] = Overwritten
			conflicts = append(conflicts, f.Path)
		}
	}
	if len(conflicts) > 0 && !opts.Force {
		return res, &ConflictError{Dir: root, Paths: conflicts}
	}
	for i, f := range tree {
		if actions[i] != Unchanged {
			if err := writeFile(root, f.Path, f.Data); err != nil {
				return res, err
			}
		}
		res.Changes = append(res.Changes, Change{f.Path, actions[i]})
	}
	return res, nil
}

// pluginFiles renders the plugin manifest and the MCP server entry.
func pluginFiles(mcpURL, version string) ([]File, error) {
	plugin := map[string]any{
		"name":        Name,
		"version":     pluginVersion(version),
		"description": "ARTEX through the artex-mcp server: the artex skill plus the server connection (token from ARTEX_MCP_TOKEN).",
		"author":      map[string]string{"name": "artex-mcp"},
	}
	mcpJSON := map[string]any{
		"mcpServers": map[string]any{
			Name: map[string]any{
				"type":    "http",
				"url":     mcpURL,
				"headers": map[string]string{"Authorization": "Bearer ${ARTEX_MCP_TOKEN}"},
			},
		},
	}
	p, err := marshal(plugin)
	if err != nil {
		return nil, err
	}
	m, err := marshal(mcpJSON)
	if err != nil {
		return nil, err
	}
	return []File{{Path: ".claude-plugin/plugin.json", Data: p}, {Path: ".mcp.json", Data: m}}, nil
}

// pluginVersion maps a build version to a semantic version for plugin.json:
// "v1.2.3" → "1.2.3"; a non-release build ("dev") → "0.0.0-dev".
func pluginVersion(v string) string {
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	if v == "" || v[0] < '0' || v[0] > '9' {
		return "0.0.0-dev"
	}
	return v
}

// --- files -----------------------------------------------------------------

// checkDirs refuses to work through a symlinked skill directory or
// subdirectory, so an install can never write into whatever a link points at.
func checkDirs(root string, files []File) error {
	dirs := map[string]bool{root: true}
	for _, f := range files {
		for d := path.Dir(f.Path); d != "."; d = path.Dir(d) {
			dirs[filepath.Join(root, filepath.FromSlash(d))] = true
		}
	}
	for _, d := range sortedKeys(dirs) {
		info, err := os.Lstat(d)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("%s is a symlink; artex-mcp will not write through it (remove the link or install elsewhere with --dir)", d)
		}
		if !info.IsDir() {
			return fmt.Errorf("%s exists and is not a directory", d)
		}
	}
	return nil
}

// readExisting reads path without following a final symlink: a link or any
// other non-regular file is reported as existing but not regular.
func readExisting(p string) (data []byte, exists, regular bool, err error) {
	info, err := os.Lstat(p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, false, nil
	}
	if err != nil {
		return nil, false, false, err
	}
	if !info.Mode().IsRegular() {
		return nil, true, false, nil
	}
	data, err = os.ReadFile(p)
	if err != nil {
		return nil, true, false, err
	}
	return data, true, true, nil
}

// writeFile writes data to root/rel atomically with mode 0644, creating
// missing directories with mode 0755.
func writeFile(root, rel string, data []byte) error {
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := mkdirs(filepath.Dir(full)); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(full), ".artex-mcp-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	_, werr := tmp.Write(data)
	cerr := tmp.Close()
	if err := errors.Join(werr, cerr, os.Chmod(name, filePerm)); err != nil {
		_ = os.Remove(name)
		return err
	}
	if err := os.Rename(name, full); err != nil {
		_ = os.Remove(name)
		return err
	}
	return nil
}

// mkdirs creates dir and its missing parents, setting 0755 on each directory
// it creates (whatever the umask); existing directories keep their mode.
func mkdirs(dir string) error {
	var missing []string
	for d := dir; ; d = filepath.Dir(d) {
		if _, err := os.Lstat(d); err == nil {
			break
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		missing = append(missing, d)
		if filepath.Dir(d) == d {
			break
		}
	}
	for i := len(missing) - 1; i >= 0; i-- {
		if err := os.Mkdir(missing[i], dirPerm); err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
		if err := os.Chmod(missing[i], dirPerm); err != nil {
			return err
		}
	}
	return nil
}

// removeEmptyParents removes the now-empty directories between rel's parent
// and root (exclusive).
func removeEmptyParents(root, rel string) {
	for d := path.Dir(rel); d != "."; d = path.Dir(d) {
		if os.Remove(filepath.Join(root, filepath.FromSlash(d))) != nil {
			return
		}
	}
}

// safeRel reports whether a manifest path stays inside the skill directory.
func safeRel(p string) bool {
	return p != "" && fs.ValidPath(p) && p != "." && p != ManifestName
}

// --- manifest --------------------------------------------------------------

func readManifest(dir string) (Manifest, bool, error) {
	data, err := os.ReadFile(filepath.Join(dir, ManifestName))
	if errors.Is(err, fs.ErrNotExist) {
		return Manifest{}, false, nil
	}
	if err != nil {
		return Manifest{}, false, err
	}
	var m Manifest
	if err := json.Unmarshal(data, &m); err != nil || m.Skill != Name {
		return Manifest{}, false, fmt.Errorf("%s is not a valid artex-mcp manifest; fix or remove it", filepath.Join(dir, ManifestName))
	}
	if m.Files == nil {
		m.Files = map[string]string{}
	}
	return m, true, nil
}

// writeManifest writes m unless the file already holds the same bytes, and
// reports whether it wrote.
func writeManifest(dir string, m Manifest) (bool, error) {
	if m.Clients == nil {
		m.Clients = []string{}
	}
	data, err := marshal(m)
	if err != nil {
		return false, err
	}
	cur, exists, regular, err := readExisting(filepath.Join(dir, ManifestName))
	if err != nil {
		return false, err
	}
	if exists && regular && bytes.Equal(cur, data) {
		return false, nil
	}
	return true, writeFile(dir, ManifestName, data)
}

// marshal renders indented JSON with a trailing newline; map keys are sorted,
// so the output is deterministic.
func marshal(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func mergeClients(old, add []string) []string {
	out := append([]string{}, old...)
	for _, c := range add {
		if !slices.Contains(out, c) {
			out = append(out, c)
		}
	}
	sort.Strings(out)
	return out
}

func hasFile(files []File, p string) bool {
	for _, f := range files {
		if f.Path == p {
			return true
		}
	}
	return false
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
