package setup

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"
)

// Step kinds, in the order Apply performs them.
const (
	kindEnvFile      = "env_file"
	kindServiceUser  = "service_user"
	kindReadOnlyRole = "read_only_role"
	kindProfile      = "profile"
	kindProfilesFile = "profiles_file"
)

// Step states. A step is journaled as pending before its change is made and
// marked done once the change is confirmed. A pending step may or may not
// have taken effect; Apply and Rollback look before they act on one.
const (
	statePending = "pending"
	stateDone    = "done"
)

// manifestVersion is the version setup writes. Older manifests are still
// read: version 1 records neither the service user's id nor the files'
// checksums, and versions 1 and 2 do not record the read-only role's OID.
// What they cannot prove setup created, rollback leaves in place, and apply
// records the missing ids, OID and checksums where it can prove them.
const manifestVersion = 3

// manifest is the journal of what setup created.
type manifest struct {
	Version  int     `json:"version"`
	ArtexURL string  `json:"artex_url"` // informational
	Steps    []*step `json:"steps"`
	// Released lists what rollback left in place and handed back to the
	// operator, each with its reason: it changed since setup created it, or
	// setup could not prove it created it. Setup no longer manages these.
	Released []*step `json:"released,omitempty"`
}

// step is one resource setup created (or is creating).
type step struct {
	Kind    string `json:"kind"`
	Name    string `json:"name"`               // file name, username, role or profile name
	State   string `json:"state"`              // pending | done
	Label   string `json:"label,omitempty"`    // profile: the agent label ("" for the upstream profile)
	Model   string `json:"model,omitempty"`    // profile: agent:<label> or upstream
	BaseURL string `json:"base_url,omitempty"` // profile: the model port URL it was created with
	ID      int64  `json:"id,omitempty"`       // profile or service user: ARTEX's id, once known
	OID     uint32 `json:"oid,omitempty"`      // read-only role: its pg_roles.oid, once known
	SHA256  string `json:"sha256,omitempty"`   // file: checksum of the content setup last wrote
	Reason  string `json:"reason,omitempty"`   // released: why rollback left it in place
	// Updated is when the step last changed; for a released step, when it
	// was handed back.
	Updated time.Time `json:"updated"`
}

var sha256RE = regexp.MustCompile(`^[0-9a-f]{64}$`)

// loadManifest reads StateDir/manifest.json; it is nil when there is none.
func (r *run) loadManifest() error {
	data, err := os.ReadFile(r.path(ManifestFile))
	if errors.Is(err, os.ErrNotExist) {
		r.m = nil
		return nil
	}
	if err != nil {
		return fmt.Errorf("setup: read the manifest: %w", err)
	}
	var m manifest
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&m); err != nil {
		return fmt.Errorf("setup: the manifest %s does not parse: %w", r.path(ManifestFile), err)
	}
	if m.Version < 1 || m.Version > manifestVersion {
		return fmt.Errorf("setup: the manifest has version %d; this artex-mcp reads versions 1 to %d", m.Version, manifestVersion)
	}
	for _, s := range m.Steps {
		if err := checkStep(s); err != nil {
			return err
		}
	}
	for _, s := range m.Released {
		if err := checkStep(s); err != nil {
			return err
		}
		if s.Reason == "" {
			return fmt.Errorf("setup: the manifest has a released step without a reason")
		}
	}
	r.m = &m
	return nil
}

func checkStep(s *step) error {
	if s == nil || s.Name == "" || (s.State != statePending && s.State != stateDone) || s.ID < 0 ||
		(s.SHA256 != "" && !sha256RE.MatchString(s.SHA256)) {
		return fmt.Errorf("setup: the manifest has a malformed step")
	}
	switch s.Kind {
	case kindEnvFile, kindProfilesFile:
		// Rollback deletes these files by name: only setup's own names.
		if s.Name != EnvFile && s.Name != ProfilesFile {
			return fmt.Errorf("setup: the manifest names an unexpected file %q", s.Name)
		}
	case kindServiceUser, kindReadOnlyRole:
	case kindProfile:
		if s.Model == "" {
			return fmt.Errorf("setup: the manifest has a malformed profile step %q", s.Name)
		}
	default:
		return fmt.Errorf("setup: the manifest has an unknown step kind %q", s.Kind)
	}
	return nil
}

// find returns the step of a kind with a name (any name when name is "").
func (r *run) find(kind, name string) *step {
	if r.m == nil {
		return nil
	}
	for _, s := range r.m.Steps {
		if s.Kind == kind && (name == "" || s.Name == name) {
			return s
		}
	}
	return nil
}

// findProfile returns the profile step for a model (agent:<label> or upstream).
func (r *run) findProfile(model string) *step {
	if r.m == nil {
		return nil
	}
	for _, s := range r.m.Steps {
		if s.Kind == kindProfile && s.Model == model {
			return s
		}
	}
	return nil
}

// begin journals s as pending (adding it if new) before its change is made.
func (r *run) begin(s *step) error {
	if r.m == nil {
		r.m = &manifest{Version: manifestVersion, ArtexURL: r.cfg.Artex.URL}
	}
	if !slices.Contains(r.m.Steps, s) {
		r.m.Steps = append(r.m.Steps, s)
	}
	s.State = statePending
	return r.save(s)
}

// finish journals s as done.
func (r *run) finish(s *step) error {
	s.State = stateDone
	return r.save(s)
}

// forget drops s from the journal: its resource is gone or never existed.
func (r *run) forget(s *step) error {
	r.m.Steps = slices.DeleteFunc(r.m.Steps, func(x *step) bool { return x == s })
	return r.save(nil)
}

// release moves s to the journal's released list: rollback leaves its
// resource in place, for the reason given, and setup no longer manages it.
func (r *run) release(s *step, reason string) error {
	r.m.Steps = slices.DeleteFunc(r.m.Steps, func(x *step) bool { return x == s })
	s.Reason = reason
	r.m.Released = append(r.m.Released, s)
	return r.save(s)
}

func (r *run) save(s *step) error {
	if s != nil {
		s.Updated = r.d.now().UTC()
	}
	r.m.Version = manifestVersion
	data, err := json.MarshalIndent(r.m, "", "  ")
	if err != nil {
		return err
	}
	if err := writeFileAtomic(r.path(ManifestFile), append(data, '\n')); err != nil {
		return fmt.Errorf("setup: journal: %w", err)
	}
	return nil
}

// writeFileAtomic replaces path with data: a 0600 temporary file in the same
// directory, fsync, rename, fsync of the directory. Use it only for a file
// setup has checked is its own; createFileAtomic makes a new one.
func writeFileAtomic(path string, data []byte) error {
	name, err := writeTemp(path, data)
	if err != nil {
		return err
	}
	defer os.Remove(name) // no-op after the rename
	if err := os.Rename(name, path); err != nil {
		return err
	}
	return syncDir(filepath.Dir(path))
}

// createFileAtomic writes data to path as a new 0600 file. Like O_EXCL it
// never replaces anything: when path exists it fails with an error matching
// os.ErrExist. The data goes to a temporary file first, which is fsynced and
// then hard-linked to path, so path never holds a partial file.
func createFileAtomic(path string, data []byte) error {
	name, err := writeTemp(path, data)
	if err != nil {
		return err
	}
	err = os.Link(name, path)
	if rerr := os.Remove(name); err == nil && rerr != nil {
		err = rerr
	}
	if err != nil {
		return err
	}
	return syncDir(filepath.Dir(path))
}

// writeTemp writes data to a new 0600 temporary file next to path, fsynced,
// and returns its name.
func writeTemp(path string, data []byte) (string, error) {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return "", err
	}
	name := tmp.Name()
	err = tmp.Chmod(0o600)
	if err == nil {
		_, err = tmp.Write(data)
	}
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(name)
		return "", err
	}
	return name, nil
}

// fileSum is the hex sha256 of a state file's content.
func fileSum(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// readStateFile reads a state file setup writes. It returns nil and no error
// when there is none, and refuses anything but a regular file.
func readStateFile(path string) ([]byte, error) {
	fi, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("setup: %w", err)
	}
	if !fi.Mode().IsRegular() {
		return nil, errNotRegular
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("setup: %w", err)
	}
	if data == nil {
		data = []byte{} // an empty file is there
	}
	return data, nil
}

var errNotRegular = errors.New("is not a regular file")

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// removeFile deletes a file setup wrote; a missing file is fine.
func removeFile(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return syncDir(filepath.Dir(path))
}

// lock takes the state directory's lock without waiting: two setup runs on
// one state directory would interleave their journals.
func (r *run) lock() error {
	f, err := os.OpenFile(r.path(lockFile), os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return fmt.Errorf("setup: lock: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return errors.New("setup: another setup run is using this state directory")
		}
		return fmt.Errorf("setup: lock: %w", err)
	}
	r.unlock = func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		f.Close()
	}
	return nil
}

// envFile is the generated-secrets file. Lines setup did not write are kept
// when it adds a variable.
type envFile struct {
	lines []string
	vals  map[string]string
}

// readEnvFile reads the env file; it returns os.ErrNotExist when there is
// none and refuses one that group or others can access.
func readEnvFile(path string) (*envFile, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("setup: %s is not a regular file", path)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("setup: %s has mode %04o; group and others must have no access (chmod 600)", path, fi.Mode().Perm())
	}
	e := &envFile{vals: map[string]string{}}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		e.lines = append(e.lines, line)
		t := strings.TrimSpace(line)
		if t == "" || t[0] == '#' {
			continue
		}
		name, value, ok := strings.Cut(strings.TrimPrefix(t, "export "), "=")
		if !ok {
			continue
		}
		value = strings.TrimSpace(value)
		if len(value) >= 2 && (value[0] == '"' || value[0] == '\'') && value[len(value)-1] == value[0] {
			value = value[1 : len(value)-1]
		}
		e.vals[strings.TrimSpace(name)] = value
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return e, nil
}

const envHeader = `# Written by artex-mcp setup: generated secrets for the artex-mcp container.
# Keep it 0600 and out of version control. setup rollback deletes this file,
# so do not add your own variables here.`

// set adds name=value (the file is new, or the variable is missing from it).
func (e *envFile) set(name, value string) {
	if len(e.lines) == 0 {
		e.lines = strings.Split(envHeader, "\n")
	}
	e.lines = append(e.lines, name+"="+value)
	e.vals[name] = value
}

func (e *envFile) bytes() []byte {
	return []byte(strings.Join(e.lines, "\n") + "\n")
}

// envSafe reports whether a value can sit unquoted in an env file read by
// docker compose (no whitespace, quotes, comments or interpolation).
func envSafe(v string) bool {
	if v == "" {
		return false
	}
	for _, c := range v {
		if c <= ' ' || c >= 0x7f || strings.ContainsRune("\"'`\\#$", c) {
			return false
		}
	}
	return true
}
