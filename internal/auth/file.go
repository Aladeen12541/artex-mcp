package auth

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"syscall"
	"time"

	"gopkg.in/yaml.v3"

	"artex-mcp/internal/core"
)

// The tokens file (tokens.yaml, mode 0600):
//
//	version: 1
//	principals:
//	  - id: p_3f9c0a1b2c3d4e5f60718293
//	    label: claude-code
//	    token_sha256: <64 hex characters>
//	    create_tasks: false
//	    grants:
//	      - task: 12
//	        grants: [review, session]
//	      - task: "*"
//	        grants: [review]
//	    created_at: 2026-12-21T09:00:00Z
//
// Tokens themselves are never stored, only their SHA-256.

const (
	fileVersion = 1
	maxFileSize = 4 << 20
	fileHeader  = "# artex-mcp principals. Managed by `artex-mcp token`; tokens are stored as SHA-256 only.\n# Keep this file mode 0600: artex-mcp refuses to load it when group or others can access it.\n"
)

var (
	idRE    = regexp.MustCompile(`^p_[0-9a-f]{8,64}$`)
	labelRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)
	hashRE  = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

type tokenFile struct {
	Version    int             `yaml:"version"`
	Principals []filePrincipal `yaml:"principals"`
}

type filePrincipal struct {
	ID          string      `yaml:"id"`
	Label       string      `yaml:"label"`
	TokenSHA256 string      `yaml:"token_sha256"`
	CreateTasks bool        `yaml:"create_tasks"`
	Grants      []fileGrant `yaml:"grants,omitempty"`
	CreatedAt   time.Time   `yaml:"created_at"`
}

type fileGrant struct {
	Task   taskRef      `yaml:"task"`
	Grants []core.Grant `yaml:"grants,flow"`
}

// taskRef is a task id or "*" (every task).
type taskRef struct {
	all bool
	id  int64
}

func parseTaskRef(s string) (taskRef, error) {
	if s == "*" {
		return taskRef{all: true}, nil
	}
	id, err := strconv.ParseInt(s, 10, 64)
	if err != nil || id <= 0 {
		return taskRef{}, fmt.Errorf("task must be a positive task id or \"*\", got %q", s)
	}
	return taskRef{id: id}, nil
}

func (t taskRef) String() string {
	if t.all {
		return "*"
	}
	return strconv.FormatInt(t.id, 10)
}

func (t *taskRef) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind != yaml.ScalarNode {
		return fmt.Errorf("line %d: task must be a task id or \"*\"", n.Line)
	}
	r, err := parseTaskRef(n.Value)
	if err != nil {
		return fmt.Errorf("line %d: %w", n.Line, err)
	}
	*t = r
	return nil
}

func (t taskRef) MarshalYAML() (any, error) {
	if t.all {
		return "*", nil
	}
	return t.id, nil
}

// readTokenFile reads and decodes the file. It refuses anything but a regular
// file, and a file that group or others can access (checked on the opened
// descriptor, so the mode checked is the mode of the bytes read).
func readTokenFile(path string) (*tokenFile, os.FileInfo, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, fmt.Errorf("tokens file: %w", err)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, nil, fmt.Errorf("tokens file: %w", err)
	}
	if !fi.Mode().IsRegular() {
		return nil, fi, fmt.Errorf("tokens file %s is not a regular file", path)
	}
	if perm := fi.Mode().Perm(); perm&0o077 != 0 {
		return nil, fi, fmt.Errorf("tokens file %s has mode %04o; group and others must have no access (chmod 600)", path, perm)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxFileSize+1))
	if err != nil {
		return nil, fi, fmt.Errorf("tokens file: %w", err)
	}
	if len(data) > maxFileSize {
		return nil, fi, fmt.Errorf("tokens file %s is larger than %d bytes", path, maxFileSize)
	}
	doc, err := decodeTokenFile(data)
	if err != nil {
		return nil, fi, fmt.Errorf("tokens file %s: %w", path, err)
	}
	return doc, fi, nil
}

func decodeTokenFile(data []byte) (*tokenFile, error) {
	doc := &tokenFile{}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(doc); err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	if doc.Version != 0 && doc.Version != fileVersion {
		return nil, fmt.Errorf("unsupported version %d", doc.Version)
	}
	return doc, nil
}

// compiled is a validated policy snapshot of the file.
type compiled struct {
	byID    map[string]*principal
	byLabel map[string]*principal
	byHash  map[[32]byte]*principal
}

type principal struct {
	core.Principal
	wildcard grantSet
	static   map[int64]grantSet
}

// compile validates the whole document; any error invalidates the policy.
func compile(doc *tokenFile) (*compiled, error) {
	c := &compiled{
		byID:    make(map[string]*principal, len(doc.Principals)),
		byLabel: make(map[string]*principal, len(doc.Principals)),
		byHash:  make(map[[32]byte]*principal, len(doc.Principals)),
	}
	for i, fp := range doc.Principals {
		where := fmt.Sprintf("principal %d", i+1)
		if !idRE.MatchString(fp.ID) {
			return nil, fmt.Errorf("%s: id must be \"p_\" followed by 8-64 lower-case hex digits", where)
		}
		if !labelRE.MatchString(fp.Label) {
			return nil, fmt.Errorf("%s (%s): label must be 1-63 characters of a-z, 0-9, '.', '_' or '-', starting with a letter or digit", where, fp.ID)
		}
		if !hashRE.MatchString(fp.TokenSHA256) {
			return nil, fmt.Errorf("%s (%s): token_sha256 must be 64 lower-case hex digits", where, fp.Label)
		}
		var h [32]byte
		if _, err := hex.Decode(h[:], []byte(fp.TokenSHA256)); err != nil {
			return nil, fmt.Errorf("%s (%s): bad token_sha256", where, fp.Label)
		}
		switch {
		case c.byID[fp.ID] != nil:
			return nil, fmt.Errorf("%s: duplicate id %s", where, fp.ID)
		case c.byLabel[fp.Label] != nil:
			return nil, fmt.Errorf("%s: duplicate label %s", where, fp.Label)
		case c.byHash[h] != nil:
			return nil, fmt.Errorf("%s (%s): token hash shared with another principal", where, fp.Label)
		}
		p := &principal{
			Principal: core.Principal{ID: fp.ID, Label: fp.Label, CreateTasks: fp.CreateTasks},
			static:    map[int64]grantSet{},
		}
		for _, g := range fp.Grants {
			set, err := parseGrants(g.Grants)
			if err != nil {
				return nil, fmt.Errorf("%s (%s), task %s: %w", where, fp.Label, g.Task, err)
			}
			if set == 0 {
				return nil, fmt.Errorf("%s (%s), task %s: empty grant list", where, fp.Label, g.Task)
			}
			if g.Task.all {
				p.wildcard |= set
			} else {
				p.static[g.Task.id] |= set
			}
		}
		c.byID[fp.ID], c.byLabel[fp.Label], c.byHash[h] = p, p, p
	}
	return c, nil
}

// writeTokenFile replaces the file atomically: a 0600 temporary file in the
// same directory, fsync, rename, fsync of the directory.
func writeTokenFile(path string, doc *tokenFile) error {
	doc.Version = fileVersion
	body, err := yaml.Marshal(doc)
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // no-op after a successful rename
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.WriteString(fileHeader); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(body); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		d.Close()
	}
	return nil
}

// lockTokenFile takes an exclusive advisory lock on <path>.lock so that
// concurrent CLI invocations do not lose each other's edits.
func lockTokenFile(path string) (unlock func(), err error) {
	f, err := os.OpenFile(path+".lock", os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, fmt.Errorf("lock tokens file: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, fmt.Errorf("lock tokens file: %w", err)
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		f.Close()
	}, nil
}

// readOrEmpty reads the file, or returns an empty document if it does not exist yet.
func readOrEmpty(path string) (*tokenFile, error) {
	doc, _, err := readTokenFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return &tokenFile{Version: fileVersion}, nil
	}
	return doc, err
}

func tokenHash(token string) [32]byte { return sha256.Sum256([]byte(token)) }

// ValidLabel reports whether s is a well-formed principal label, as used in
// agent:<label> routes and model names.
func ValidLabel(s string) bool { return labelRE.MatchString(s) }

// ValidPrincipalID reports whether s is a well-formed principal ID.
func ValidPrincipalID(s string) bool { return idRE.MatchString(s) }
