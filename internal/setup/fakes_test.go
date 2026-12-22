package setup

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"artex-mcp/internal/artexapi"
	"artex-mcp/internal/artexdb"
	"artex-mcp/internal/config"
)

const (
	testAdminDSN  = "postgres://artex:Admin-Db-Secret-1@postgres:5432/artex?sslmode=disable"
	testAdminUser = "ARTEX"
	testAdminPass = "Admin-Artex-Secret-2"
)

// fakeDB is ARTEX's database as setup sees it through the admin DSN.
type fakeDB struct {
	mu    sync.Mutex
	users map[string]string // lower(username) → password
	// rows remembers the id each user got. Tests write users directly, so a
	// user is its name and password: another password under a name is
	// another user (a replacement), with a new id.
	rows   map[string]fakeRow
	lastID int64
	// The read-only role: whether it exists, its password and its OID. A
	// role a test writes directly (role = true) gets a new OID on the next
	// look; replaceRole stands for a role dropped and created again.
	role          bool
	rolePW        string
	roleOID       uint32
	lastOID       uint32
	calls         []string
	createErr     error // returned by the next CreateUser, after it took effect when createdAnyway
	createdAnyway bool
	applyErr      error // returned by the next ApplyRole, after it took effect when appliedAnyway
	appliedAnyway bool
	beforeApply   func() // runs once, as the next ApplyRole starts: another session's change
	dropErr       error
}

type fakeRow struct {
	id int64
	pw string
}

func newFakeDB() *fakeDB {
	// The first role gets OID 16384, the first OID of a new PostgreSQL cluster.
	return &fakeDB{users: map[string]string{}, rows: map[string]fakeRow{}, lastOID: 16383}
}

func (f *fakeDB) call(c string) { f.calls = append(f.calls, c) }

// idOf returns the id of the user with the name, 0 when there is none. The
// caller holds mu.
func (f *fakeDB) idOf(u string) int64 {
	u = strings.ToLower(u)
	pw, ok := f.users[u]
	if !ok {
		return 0
	}
	if r, ok := f.rows[u]; ok && r.pw == pw {
		return r.id
	}
	f.lastID++
	f.rows[u] = fakeRow{id: f.lastID, pw: pw}
	return f.lastID
}

func (f *fakeDB) UserExists(_ context.Context, u string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.users[strings.ToLower(u)]
	return ok, nil
}

func (f *fakeDB) LocalUser(_ context.Context, u string, pw config.Secret) (int64, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id := f.idOf(u)
	return id, id != 0 && pw.IsSet() && f.users[strings.ToLower(u)] == pw.Value(), nil
}

func (f *fakeDB) CreateUser(_ context.Context, u string, pw config.Secret) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.call("create-user " + u)
	if n := len(pw.Value()); n < 16 || n > 72 {
		return 0, fmt.Errorf("bad password length %d", n)
	}
	if err := f.createErr; err != nil {
		f.createErr = nil
		if f.createdAnyway {
			f.users[strings.ToLower(u)] = pw.Value()
		}
		return 0, err
	}
	if _, ok := f.users[strings.ToLower(u)]; ok {
		return 0, artexdb.ErrUserExists
	}
	f.users[strings.ToLower(u)] = pw.Value()
	return f.idOf(u), nil
}

// DeleteUser deletes the user only when both the id and the name match, as
// the real statement does.
func (f *fakeDB) DeleteUser(_ context.Context, id int64, u string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.call(fmt.Sprintf("delete-user %d %s", id, u))
	if id == 0 || f.idOf(u) != id {
		return false, nil
	}
	delete(f.users, strings.ToLower(u))
	delete(f.rows, strings.ToLower(u))
	return true, nil
}

// oidOfRole returns the role's OID, 0 when there is none. The caller holds mu.
func (f *fakeDB) oidOfRole() uint32 {
	switch {
	case !f.role:
		f.roleOID = 0
	case f.roleOID == 0:
		f.lastOID++
		f.roleOID = f.lastOID
	}
	return f.roleOID
}

// replaceRole drops the role and creates another under its name with the
// password, as someone else might: the new role has another OID.
func (f *fakeDB) replaceRole(pw string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.role, f.rolePW, f.roleOID = true, pw, 0
}

func (f *fakeDB) RoleOID(context.Context) (uint32, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.oidOfRole(), nil
}

// RoleLogin lets in the role with its own password only.
func (f *fakeDB) RoleLogin(_ context.Context, dsn config.Secret) (uint32, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	u, err := url.Parse(dsn.Value())
	if err != nil {
		return 0, false, err
	}
	pw, _ := u.User.Password()
	if !f.role || u.User.Username() != "artex_brain_ro" || pw != f.rolePW {
		return 0, false, nil
	}
	return f.oidOfRole(), true, nil
}

var roPasswordRE = regexp.MustCompile(`^[\x21-\x7e]{16,128}$`)

// ApplyRole applies to the role with the OID only, or creates the role when
// oid is 0 and there is none, as the real check does.
func (f *fakeDB) ApplyRole(_ context.Context, oid uint32, pw config.Secret) (uint32, error) {
	if fn := f.beforeApply; fn != nil {
		f.beforeApply = nil
		fn()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.call(fmt.Sprintf("apply-role %d", oid))
	if !roPasswordRE.MatchString(pw.Value()) {
		return 0, fmt.Errorf("bad read-only password")
	}
	if f.oidOfRole() != oid {
		return 0, artexdb.ErrRoleChanged
	}
	if err := f.applyErr; err != nil {
		f.applyErr = nil
		if f.appliedAnyway {
			f.role, f.rolePW = true, pw.Value()
		}
		return 0, err
	}
	f.role, f.rolePW = true, pw.Value()
	return f.oidOfRole(), nil
}

// DropRole drops the role only while it has the OID, as the real check does.
func (f *fakeDB) DropRole(_ context.Context, oid uint32) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.call(fmt.Sprintf("drop-role %d", oid))
	if f.dropErr != nil {
		return false, f.dropErr
	}
	if oid == 0 || f.oidOfRole() != oid {
		return false, nil
	}
	f.role, f.rolePW, f.roleOID = false, "", 0
	return true, nil
}

// fakeARTEX holds the LLM profiles and checks logins: the admin account, or
// a service user that exists in the fake database.
type fakeARTEX struct {
	mu       sync.Mutex
	db       database // service users log in with their password there
	profiles []artexapi.Profile
	keys     map[int64]string // profile id → the key it was created with
	nextID   int64
	calls    []string
	open     int // sessions not closed

	refuse     error // CreateProfile fails without creating
	lostAnswer bool  // CreateProfile creates, then fails
	active     int64 // DeleteProfile answers 409 for this id
}

func newFakeARTEX(db database) *fakeARTEX {
	return &fakeARTEX{db: db, keys: map[int64]string{}, nextID: 100}
}

func (f *fakeARTEX) call(c string) { f.calls = append(f.calls, c) }

// add creates a profile directly, as an ARTEX user would in the UI.
func (f *fakeARTEX) add(p artexapi.Profile) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextID++
	p.ID = artexapi.ID(f.nextID)
	f.profiles = append(f.profiles, p)
	return f.nextID
}

func (f *fakeARTEX) byName(name string) *artexapi.Profile {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.profiles {
		if f.profiles[i].Name == name {
			return &f.profiles[i]
		}
	}
	return nil
}

func (f *fakeARTEX) edit(id int64, fn func(*artexapi.Profile)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.profiles {
		if int64(f.profiles[i].ID) == id {
			fn(&f.profiles[i])
		}
	}
}

func (f *fakeARTEX) remove(id int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.profiles = slices.DeleteFunc(f.profiles, func(p artexapi.Profile) bool { return int64(p.ID) == id })
}

type fakeSession struct {
	f          *fakeARTEX
	user, pass string
}

func (s *fakeSession) auth() error {
	if s.user == testAdminUser && s.pass == testAdminPass {
		return nil
	}
	if _, ok, _ := s.f.db.LocalUser(context.Background(), s.user, config.NewSecret(s.pass)); ok && s.user != testAdminUser {
		return nil
	}
	return &artexapi.Error{Method: "POST", Route: "/api/auth/login", Status: 401}
}

func (s *fakeSession) Profiles(context.Context) ([]artexapi.Profile, error) {
	if err := s.auth(); err != nil {
		return nil, err
	}
	s.f.mu.Lock()
	defer s.f.mu.Unlock()
	return slices.Clone(s.f.profiles), nil
}

func (s *fakeSession) CreateProfile(_ context.Context, p artexapi.ProfileSpec) (int64, error) {
	if err := s.auth(); err != nil {
		return 0, err
	}
	f := s.f
	f.mu.Lock()
	defer f.mu.Unlock()
	f.call("create-profile " + p.Name)
	if f.refuse != nil {
		return 0, f.refuse
	}
	for _, x := range f.profiles {
		if x.Name == p.Name {
			return 0, &artexapi.Error{Method: "POST", Route: "/api/llm/profiles", Status: 409}
		}
	}
	f.nextID++
	hint := ""
	if k := p.APIKey.Value(); len(k) > 4 {
		hint = "…" + k[len(k)-4:]
	}
	mode := ""
	if p.SessionHeaderKey != "" {
		mode = "custom"
	}
	f.profiles = append(f.profiles, artexapi.Profile{
		ID: artexapi.ID(f.nextID), Name: p.Name, Format: "openai", BaseURL: p.BaseURL, Model: p.Model,
		APIKeyHint: hint, PoolExclude: p.PoolExclude, Streaming: true,
		SessionHeaderKey: p.SessionHeaderKey, SessionHeaderMode: mode, SessionRecoveryMode: "off", PromptCacheKeyMode: "off",
	})
	f.keys[f.nextID] = p.APIKey.Value()
	if f.lostAnswer {
		f.lostAnswer = false
		return 0, fmt.Errorf("artex: POST /api/llm/profiles: connection reset")
	}
	return f.nextID, nil
}

func (s *fakeSession) DeleteProfile(_ context.Context, id int64) error {
	if err := s.auth(); err != nil {
		return err
	}
	f := s.f
	f.mu.Lock()
	defer f.mu.Unlock()
	f.call(fmt.Sprintf("delete-profile %d", id))
	if id == f.active {
		return &artexapi.Error{Method: "DELETE", Route: "/api/llm/profiles/{id}", Status: 409, Reason: "the currently active LLM profile cannot be deleted"}
	}
	n := len(f.profiles)
	f.profiles = slices.DeleteFunc(f.profiles, func(p artexapi.Profile) bool { return int64(p.ID) == id })
	if len(f.profiles) == n {
		return &artexapi.Error{Method: "DELETE", Route: "/api/llm/profiles/{id}", Status: 404}
	}
	return nil
}

func (s *fakeSession) Close(context.Context) {
	s.f.mu.Lock()
	s.f.open--
	s.f.mu.Unlock()
}

// harness runs setup against the fakes in a temporary state directory.
type harness struct {
	t     *testing.T
	cfg   *config.Config
	dir   string
	db    *fakeDB
	artex *fakeARTEX
	out   bytes.Buffer
	now   time.Time
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	cfg := config.Default()
	cfg.Upstream.BaseURL = "http://fakeupstream:8080/v1"
	cfg.Upstream.Model = "deepseek-chat"
	cfg.TokensFile = filepath.Join(t.TempDir(), "tokens.yaml")
	db := newFakeDB()
	return &harness{
		t: t, cfg: cfg, dir: filepath.Join(t.TempDir(), "state"),
		db: db, artex: newFakeARTEX(db),
		now: time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC),
	}
}

func (h *harness) opts(labels ...string) Options {
	return Options{
		Config:    h.cfg,
		AdminDSN:  config.NewSecret(testAdminDSN),
		StateDir:  h.dir,
		Labels:    labels,
		AdminUser: testAdminUser,
		AdminPass: config.NewSecret(testAdminPass),
		Out:       &h.out,
	}
}

func (h *harness) deps() deps {
	return deps{
		db: func(dsn config.Secret) database {
			if dsn.Value() != testAdminDSN {
				h.t.Errorf("setup used another admin DSN")
			}
			return h.db
		},
		profiles: func(o artexapi.Options) (profileAPI, error) {
			if o.BaseURL != h.cfg.Artex.URL {
				h.t.Errorf("ARTEX URL %q", o.BaseURL)
			}
			h.artex.mu.Lock()
			h.artex.open++
			h.artex.mu.Unlock()
			return &fakeSession{f: h.artex, user: o.Username, pass: o.Password.Value()}, nil
		},
		serviceModels: func(ctx context.Context, o artexapi.Options) (map[int64]string, error) {
			s := &fakeSession{f: h.artex, user: o.Username, pass: o.Password.Value()}
			list, err := s.Profiles(ctx)
			if err != nil {
				return nil, err
			}
			m := map[int64]string{}
			for _, p := range list {
				m[int64(p.ID)] = p.Model
			}
			return m, nil
		},
		checkReadOnly: func(_ context.Context, dsn config.Secret) error {
			u, err := url.Parse(dsn.Value())
			if err != nil {
				return err
			}
			pw, _ := u.User.Password()
			h.db.mu.Lock()
			defer h.db.mu.Unlock()
			if !h.db.role || u.User.Username() != "artex_brain_ro" || pw != h.db.rolePW {
				return fmt.Errorf("read-only login failed")
			}
			return nil
		},
		rand: rand.Reader,
		now:  func() time.Time { return h.now },
	}
}

func (h *harness) apply(labels ...string) error {
	h.out.Reset()
	return apply(context.Background(), h.opts(labels...), h.deps())
}

func (h *harness) rollback() error {
	_, err := h.rollbackResult()
	return err
}

func (h *harness) rollbackResult() (RollbackResult, error) {
	h.out.Reset()
	return rollback(context.Background(), h.opts(), h.deps())
}

func (h *harness) verify(labels ...string) error {
	h.out.Reset()
	return verify(context.Background(), h.opts(labels...), h.deps())
}

func (h *harness) preview(o Options) error {
	h.out.Reset()
	return preview(context.Background(), o, h.deps())
}

// env reads the generated env file.
func (h *harness) env() map[string]string {
	h.t.Helper()
	e, err := readEnvFile(filepath.Join(h.dir, EnvFile))
	if err != nil {
		h.t.Fatal(err)
	}
	return e.vals
}

func (h *harness) manifest() *manifest {
	h.t.Helper()
	r := &run{dir: h.dir}
	if err := r.loadManifest(); err != nil {
		h.t.Fatal(err)
	}
	return r.m
}

// roleStep returns the manifest's read-only role step.
func (h *harness) roleStep() *step {
	h.t.Helper()
	if m := h.manifest(); m != nil {
		for _, s := range m.Steps {
			if s.Kind == kindReadOnlyRole {
				return s
			}
		}
	}
	h.t.Fatal("the manifest records no read-only role")
	return nil
}

// noSecretsIn fails if the output shows any generated or admin secret.
func (h *harness) noSecretsIn(out string) {
	h.t.Helper()
	secretsSeen := []string{"Admin-Db-Secret-1", testAdminPass}
	if e, err := readEnvFile(filepath.Join(h.dir, EnvFile)); err == nil {
		for _, v := range e.vals {
			secretsSeen = append(secretsSeen, v)
			if u, err := url.Parse(v); err == nil && u.User != nil {
				pw, _ := u.User.Password()
				secretsSeen = append(secretsSeen, pw)
			}
		}
	}
	for _, s := range secretsSeen {
		if s != "" && strings.Contains(out, s) {
			h.t.Fatalf("output shows a secret:\n%s", out)
		}
	}
}

func fileMode(t *testing.T, path string) os.FileMode {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Mode().Perm()
}
