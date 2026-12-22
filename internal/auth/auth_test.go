package auth

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"artex-mcp/internal/core"
)

// memStore is an in-memory GrantStore.
type memStore struct {
	mu      sync.Mutex
	rows    map[memKey]AutoGrant
	saves   int
	failAll error
}

type memKey struct {
	p string
	t int64
	g core.Grant
}

func newMemStore() *memStore { return &memStore{rows: map[memKey]AutoGrant{}} }

func (m *memStore) LoadAutoGrants(context.Context) ([]AutoGrant, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failAll != nil {
		return nil, m.failAll
	}
	out := make([]AutoGrant, 0, len(m.rows))
	for _, r := range m.rows {
		out = append(out, r)
	}
	return out, nil
}

func (m *memStore) SaveAutoGrants(_ context.Context, gs []AutoGrant) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failAll != nil {
		return m.failAll
	}
	m.saves++
	for _, g := range gs {
		k := memKey{g.PrincipalID, g.TaskID, g.Grant}
		if _, ok := m.rows[k]; !ok {
			m.rows[k] = g
		}
	}
	return nil
}

func (m *memStore) DeleteAutoGrants(_ context.Context, principalID string, taskID int64, grants []core.Grant) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for k := range m.rows {
		if k.p == principalID && (taskID == 0 || k.t == taskID) && (len(grants) == 0 || slices.Contains(grants, k.g)) {
			delete(m.rows, k)
		}
	}
	return nil
}

func (m *memStore) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.rows)
}

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

type fixture struct {
	t     *testing.T
	path  string
	store *memStore
	admin *Admin
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	path := filepath.Join(t.TempDir(), "tokens.yaml")
	st := newMemStore()
	return &fixture{t: t, path: path, store: st, admin: NewAdmin(path, st)}
}

func (f *fixture) add(label string) string {
	f.t.Helper()
	tok, err := f.admin.AddToken(label)
	if err != nil {
		f.t.Fatal(err)
	}
	return tok
}

func (f *fixture) open() *Policy {
	f.t.Helper()
	p, err := Open(context.Background(), f.path, f.store, Options{Logger: quiet})
	if err != nil {
		f.t.Fatal(err)
	}
	return p
}

func fired(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func TestAddTokenAndAuthenticate(t *testing.T) {
	f := newFixture(t)
	tok := f.add("claude-code")
	if !strings.HasPrefix(tok, TokenPrefix) || len(tok) != len(TokenPrefix)+64 {
		t.Fatalf("token format: %d chars", len(tok))
	}
	fi, err := os.Stat(f.path)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("tokens file mode = %v, %v", fi.Mode(), err)
	}
	data, _ := os.ReadFile(f.path)
	if strings.Contains(string(data), tok) || strings.Contains(string(data), tok[len(TokenPrefix):]) {
		t.Fatal("token stored in clear")
	}
	if _, err := f.admin.AddToken("claude-code"); err == nil {
		t.Fatal("duplicate label accepted")
	}
	for _, bad := range []string{"", "Claude", "-x", "a b", strings.Repeat("a", 64), "agent:x"} {
		if _, err := f.admin.AddToken(bad); err == nil {
			t.Errorf("label %q accepted", bad)
		}
	}

	p := f.open()
	pr, ok := p.Authenticate(tok)
	if !ok || pr.Label != "claude-code" || !idRE.MatchString(pr.ID) || pr.CreateTasks {
		t.Fatalf("Authenticate = %+v, %v", pr, ok)
	}
	for _, bad := range []string{"", tok + "x", tok[:len(tok)-1], strings.ToUpper(tok), " " + tok, "Bearer " + tok, strings.Repeat("a", 600)} {
		if _, ok := p.Authenticate(bad); ok {
			t.Errorf("Authenticate(%q) succeeded", bad)
		}
	}
	if got, ok := p.Principal(pr.ID); !ok || got != pr {
		t.Error("Principal by id")
	}
	if got, ok := p.PrincipalByLabel("claude-code"); !ok || got != pr {
		t.Error("PrincipalByLabel")
	}
	if _, ok := p.PrincipalByLabel("nobody"); ok {
		t.Error("unknown label")
	}
	if ps := p.Principals(); len(ps) != 1 || ps[0] != pr {
		t.Errorf("Principals = %v", ps)
	}
}

func TestRefusesLooseFileMode(t *testing.T) {
	f := newFixture(t)
	f.add("codex")
	for _, mode := range []os.FileMode{0o640, 0o604, 0o660} {
		if err := os.Chmod(f.path, mode); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(context.Background(), f.path, f.store, Options{Logger: quiet}); err == nil || !strings.Contains(err.Error(), "chmod 600") {
			t.Errorf("mode %o: Open err = %v", mode, err)
		}
		if _, err := f.admin.AddToken("other"); err == nil {
			t.Errorf("mode %o: Admin edited a loose file", mode)
		}
	}
	if err := os.Chmod(f.path, 0o400); err != nil {
		t.Fatal(err)
	}
	f.open() // owner read-only is fine
}

func TestOpenErrors(t *testing.T) {
	f := newFixture(t)
	if _, err := Open(context.Background(), f.path, f.store, Options{Logger: quiet}); err == nil {
		t.Fatal("missing file accepted")
	}
	f.add("codex")
	if _, err := Open(context.Background(), f.path, nil, Options{Logger: quiet}); err == nil {
		t.Fatal("nil store accepted")
	}
	f.store.failAll = errors.New("db down")
	if _, err := Open(context.Background(), f.path, f.store, Options{Logger: quiet}); err == nil {
		t.Fatal("store failure ignored")
	}
}

const validHash = "0000000000000000000000000000000000000000000000000000000000000001"

func TestCompileRejects(t *testing.T) {
	head := "version: 1\nprincipals:\n"
	p := func(id, label, hash, extra string) string {
		return "  - id: " + id + "\n    label: " + label + "\n    token_sha256: \"" + hash + "\"\n    created_at: 2026-12-01T00:00:00Z\n" + extra
	}
	ok := p("p_00000001", "a", validHash, "")
	cases := map[string]string{
		"bad id":          head + p("x_1", "a", validHash, ""),
		"short id":        head + p("p_0001", "a", validHash, ""),
		"bad label":       head + p("p_00000001", "A", validHash, ""),
		"bad hash":        head + p("p_00000001", "a", "abc", ""),
		"upper hash":      head + p("p_00000001", "a", strings.ToUpper(validHash[:63])+"A", ""),
		"duplicate id":    head + ok + p("p_00000001", "b", strings.Replace(validHash, "1", "2", 1), ""),
		"duplicate label": head + ok + p("p_00000002", "a", strings.Replace(validHash, "1", "2", 1), ""),
		"shared hash":     head + ok + p("p_00000002", "b", validHash, ""),
		"unknown grant":   head + p("p_00000001", "a", validHash, "    grants: [{task: 1, grants: [admin]}]\n"),
		"empty grants":    head + p("p_00000001", "a", validHash, "    grants: [{task: 1, grants: []}]\n"),
		"zero task":       head + p("p_00000001", "a", validHash, "    grants: [{task: 0, grants: [review]}]\n"),
		"text task":       head + p("p_00000001", "a", validHash, "    grants: [{task: all, grants: [review]}]\n"),
		"unknown field":   head + p("p_00000001", "a", validHash, "    admin: true\n"),
		"version":         "version: 2\nprincipals: []\n",
	}
	for name, doc := range cases {
		t.Run(name, func(t *testing.T) {
			d, err := decodeTokenFile([]byte(doc))
			if err == nil {
				_, err = compile(d)
			}
			if err == nil {
				t.Fatal("accepted")
			}
		})
	}
	d, err := decodeTokenFile([]byte(head + p("p_00000001", "a", validHash, "    grants: [{task: \"*\", grants: [review]}, {task: 7, grants: [session, session]}]\n")))
	if err != nil {
		t.Fatal(err)
	}
	c, err := compile(d)
	if err != nil {
		t.Fatal(err)
	}
	pr := c.byLabel["a"]
	if !pr.wildcard.has(core.GrantReview) || !pr.static[7].has(core.GrantSession) {
		t.Errorf("compiled = %+v", pr)
	}
}

func TestGrantsHasTasks(t *testing.T) {
	f := newFixture(t)
	f.add("codex")
	f.add("hermes")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(f.admin.Grant("codex", "12", core.GrantReview, core.GrantSession))
	must(f.admin.Grant("codex", "12", core.GrantOperator)) // merges
	must(f.admin.Grant("codex", "5", core.GrantTranscript))
	must(f.admin.Grant("hermes", "*", core.GrantReview))
	for _, bad := range []struct{ label, task string }{{"nobody", "1"}, {"codex", "0"}, {"codex", "-1"}, {"codex", "x"}, {"codex", ""}} {
		if err := f.admin.Grant(bad.label, bad.task, core.GrantReview); err == nil {
			t.Errorf("Grant(%q, %q) accepted", bad.label, bad.task)
		}
	}
	if err := f.admin.Grant("codex", "1", "admin"); err == nil {
		t.Error("unknown grant accepted")
	}
	if err := f.admin.Grant("codex", "1"); err == nil {
		t.Error("empty grant list accepted")
	}

	p := f.open()
	codex, _ := p.PrincipalByLabel("codex")
	hermes, _ := p.PrincipalByLabel("hermes")
	cases := []struct {
		who  string
		task int64
		g    core.Grant
		want bool
	}{
		{codex.ID, 12, core.GrantReview, true},
		{codex.ID, 12, core.GrantOperator, true},
		{codex.ID, 12, core.GrantTranscript, false},
		{codex.ID, 13, core.GrantReview, false},
		{codex.ID, 5, core.GrantTranscript, true},
		{codex.ID, 0, core.GrantReview, false},
		{codex.ID, 12, "admin", false},
		{hermes.ID, 999, core.GrantReview, true},
		{hermes.ID, 999, core.GrantSession, false},
		{"p_deadbeef", 12, core.GrantReview, false},
	}
	for _, c := range cases {
		if got := p.Has(c.who, c.task, c.g); got != c.want {
			t.Errorf("Has(%s, %d, %s) = %v", c.who, c.task, c.g, got)
		}
	}
	if all, ids := p.Tasks(codex.ID, core.GrantReview); all || !slices.Equal(ids, []int64{12}) {
		t.Errorf("Tasks(codex, review) = %v %v", all, ids)
	}
	if all, _ := p.Tasks(hermes.ID, core.GrantReview); !all {
		t.Error("wildcard not reported")
	}
	if all, ids := p.Tasks(hermes.ID, core.GrantSession); all || ids != nil {
		t.Errorf("Tasks(hermes, session) = %v %v", all, ids)
	}
}

func TestGrantAuto(t *testing.T) {
	f := newFixture(t)
	f.add("claude")
	p := f.open()
	ctx := context.Background()
	c, _ := p.PrincipalByLabel("claude")

	ch := p.Changed()
	if err := p.GrantAuto(ctx, c.ID, 7, []core.Grant{core.GrantSession, core.GrantReview}, core.GrantSourceAddressed); err != nil {
		t.Fatal(err)
	}
	if !fired(ch) || !p.Has(c.ID, 7, core.GrantSession) || !p.Has(c.ID, 7, core.GrantReview) || p.Has(c.ID, 7, core.GrantOperator) {
		t.Fatal("addressed grant not applied")
	}
	if f.store.count() != 2 || f.store.saves != 1 {
		t.Fatalf("store rows=%d saves=%d", f.store.count(), f.store.saves)
	}
	// Idempotent: no write, no signal.
	ch = p.Changed()
	if err := p.GrantAuto(ctx, c.ID, 7, []core.Grant{core.GrantSession}, core.GrantSourceAddressed); err != nil {
		t.Fatal(err)
	}
	if fired(ch) || f.store.saves != 1 {
		t.Error("repeat grant wrote or signalled")
	}
	if err := p.GrantAuto(ctx, c.ID, 8, []core.Grant{core.GrantSession, core.GrantReview, core.GrantOperator}, core.GrantSourceCreator); err != nil {
		t.Fatal(err)
	}
	if all, ids := p.Tasks(c.ID, core.GrantReview); all || !slices.Equal(ids, []int64{7, 8}) {
		t.Errorf("Tasks = %v %v", all, ids)
	}

	refused := []struct {
		id     string
		task   int64
		grants []core.Grant
		source string
		want   error
	}{
		{c.ID, 7, []core.Grant{core.GrantOperator}, core.GrantSourceAddressed, nil},
		{c.ID, 7, []core.Grant{core.GrantTranscript}, core.GrantSourceCreator, nil},
		{c.ID, 7, []core.Grant{core.GrantReview}, core.GrantSourceToken, nil},
		{c.ID, 7, []core.Grant{core.GrantReview}, "bogus", nil},
		{c.ID, 0, []core.Grant{core.GrantReview}, core.GrantSourceAddressed, nil},
		{c.ID, 7, []core.Grant{"admin"}, core.GrantSourceAddressed, nil},
		{"p_deadbeef", 7, []core.Grant{core.GrantReview}, core.GrantSourceAddressed, ErrUnknownPrincipal},
	}
	for _, r := range refused {
		err := p.GrantAuto(ctx, r.id, r.task, r.grants, r.source)
		if err == nil || (r.want != nil && !errors.Is(err, r.want)) {
			t.Errorf("GrantAuto(%v, %s) = %v", r.grants, r.source, err)
		}
	}

	// Persisted grants survive a restart.
	p2 := f.open()
	if !p2.Has(c.ID, 8, core.GrantOperator) || !p2.Has(c.ID, 7, core.GrantSession) {
		t.Error("automatic grants not reloaded")
	}

	// A store failure leaves memory unchanged.
	f.store.failAll = errors.New("disk full")
	if err := p.GrantAuto(ctx, c.ID, 9, []core.Grant{core.GrantReview}, core.GrantSourceAddressed); err == nil || p.Has(c.ID, 9, core.GrantReview) {
		t.Error("grant applied despite store failure")
	}
}

func TestRevokeAndUngrant(t *testing.T) {
	f := newFixture(t)
	tok := f.add("claude")
	f.add("codex")
	ctx := context.Background()
	if err := f.admin.Grant("claude", "3", core.GrantReview, core.GrantSession); err != nil {
		t.Fatal(err)
	}
	if err := f.admin.Grant("claude", "*", core.GrantReview); err != nil {
		t.Fatal(err)
	}
	p := f.open()
	c, _ := p.PrincipalByLabel("claude")
	if err := p.GrantAuto(ctx, c.ID, 3, []core.Grant{core.GrantSession, core.GrantReview}, core.GrantSourceAddressed); err != nil {
		t.Fatal(err)
	}
	if err := p.GrantAuto(ctx, c.ID, 4, []core.Grant{core.GrantSession}, core.GrantSourceAddressed); err != nil {
		t.Fatal(err)
	}

	// Ungrant session on task 3 removes the explicit and the automatic grant.
	if err := f.admin.Ungrant(ctx, "claude", "3", core.GrantSession); err != nil {
		t.Fatal(err)
	}
	ch := p.Changed()
	if err := p.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	if !fired(ch) {
		t.Error("reload did not signal")
	}
	if p.Has(c.ID, 3, core.GrantSession) || !p.Has(c.ID, 3, core.GrantReview) || !p.Has(c.ID, 4, core.GrantSession) {
		t.Error("ungrant on one task")
	}
	list, err := f.admin.List(ctx)
	if err != nil || len(list) != 2 || list[0].Label != "claude" {
		t.Fatalf("List = %+v, %v", list, err)
	}
	if len(list[0].AutoGrants) != 2 { // review on 3, session on 4
		t.Errorf("auto grants after ungrant = %+v", list[0].AutoGrants)
	}

	// Ungrant everything everywhere, including the wildcard.
	if err := f.admin.Ungrant(ctx, "claude", "*"); err != nil {
		t.Fatal(err)
	}
	if err := p.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	for _, task := range []int64{3, 4, 99} {
		for _, g := range allGrants {
			if p.Has(c.ID, task, g) {
				t.Errorf("still has %s on %d", g, task)
			}
		}
	}
	if f.store.count() != 0 {
		t.Errorf("automatic grants left: %d", f.store.count())
	}

	// Revoke: the token stops working at the next reload.
	if err := p.GrantAuto(ctx, c.ID, 5, []core.Grant{core.GrantReview}, core.GrantSourceAddressed); err != nil {
		t.Fatal(err)
	}
	if err := f.admin.Revoke(ctx, "claude"); err != nil {
		t.Fatal(err)
	}
	if err := f.admin.Revoke(ctx, "claude"); err == nil {
		t.Error("second revoke succeeded")
	}
	ch = p.Changed()
	if err := p.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	if !fired(ch) {
		t.Error("revocation did not signal")
	}
	if _, ok := p.Authenticate(tok); ok {
		t.Error("revoked token authenticates")
	}
	if _, ok := p.Principal(c.ID); ok || p.Has(c.ID, 5, core.GrantReview) || f.store.count() != 0 {
		t.Error("revoked principal keeps access")
	}
	if _, ok := p.PrincipalByLabel("codex"); !ok {
		t.Error("other principal lost")
	}
}

func TestSetCreateTasks(t *testing.T) {
	f := newFixture(t)
	f.add("codex")
	if err := f.admin.SetCreateTasks("codex", true); err != nil {
		t.Fatal(err)
	}
	if err := f.admin.SetCreateTasks("nobody", true); err == nil {
		t.Error("unknown label accepted")
	}
	p := f.open()
	if c, _ := p.PrincipalByLabel("codex"); !c.CreateTasks {
		t.Error("create_tasks not set")
	}
}

func TestInvalidReloadDeniesAll(t *testing.T) {
	f := newFixture(t)
	tok := f.add("codex")
	if err := f.admin.Grant("codex", "*", core.GrantReview); err != nil {
		t.Fatal(err)
	}
	p := f.open()
	c, _ := p.PrincipalByLabel("codex")
	ctx := context.Background()

	if err := os.WriteFile(f.path, []byte("principals: [{id: nope}]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ch := p.Changed()
	if err := p.Reload(ctx); err == nil {
		t.Fatal("invalid file accepted")
	}
	if !fired(ch) || p.Valid() || p.Err() == nil {
		t.Fatal("invalid state not reported")
	}
	if _, ok := p.Authenticate(tok); ok || p.Has(c.ID, 1, core.GrantReview) || p.Principals() != nil {
		t.Fatal("invalid policy still grants")
	}
	if all, ids := p.Tasks(c.ID, core.GrantReview); all || ids != nil {
		t.Fatal("Tasks under invalid policy")
	}
	if err := p.GrantAuto(ctx, c.ID, 1, []core.Grant{core.GrantReview}, core.GrantSourceAddressed); !errors.Is(err, ErrPolicyInvalid) {
		t.Fatalf("GrantAuto under invalid policy = %v", err)
	}
	if _, err := f.admin.AddToken("x"); err == nil {
		t.Fatal("Admin edited an invalid file")
	}
}

// A reload that cannot read the automatic grants applies the tokens file, holds
// no automatic grant meanwhile, and is tried again until the store answers.
func TestReloadRetriesAutomaticGrants(t *testing.T) {
	f := newFixture(t)
	tok, gone := f.add("codex"), f.add("claude")
	if err := f.admin.Grant("codex", "7", core.GrantReview); err != nil {
		t.Fatal(err)
	}
	p, err := Open(context.Background(), f.path, f.store, Options{Logger: quiet, PollInterval: 5 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c, _ := p.PrincipalByLabel("codex")
	if err := p.GrantAuto(ctx, c.ID, 5, []core.Grant{core.GrantSession}, core.GrantSourceAddressed); err != nil {
		t.Fatal(err)
	}
	go p.Run(ctx)
	fail := func(err error) {
		f.store.mu.Lock()
		defer f.store.mu.Unlock()
		f.store.failAll = err
	}
	until := func(what string, cond func() bool) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); !cond(); time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s", what)
			}
		}
	}

	fail(errors.New("database is locked"))
	if err := f.admin.Revoke(ctx, "claude"); err != nil {
		t.Fatal(err)
	}
	until("the failed load to show", func() bool { return p.Err() != nil })
	if _, ok := p.Authenticate(gone); ok {
		t.Error("a token revoked in the file still works")
	}
	if _, ok := p.Authenticate(tok); !ok || !p.Valid() || !p.Has(c.ID, 7, core.GrantReview) {
		t.Error("the tokens file is valid: its principals and explicit grants should hold")
	}
	if p.Has(c.ID, 5, core.GrantSession) {
		t.Error("an automatic grant that could not be read again still holds")
	}

	fail(nil) // the file does not change again
	until("the automatic grants to come back", func() bool { return p.Has(c.ID, 5, core.GrantSession) })
	if p.Err() != nil {
		t.Errorf("Err after recovery = %v", p.Err())
	}
}

func TestRunReloadsOnChangeAndSIGHUP(t *testing.T) {
	// Keep SIGHUP from terminating the test binary before Run registers.
	guard := make(chan os.Signal, 1)
	signal.Notify(guard, syscall.SIGHUP)
	defer signal.Stop(guard)

	f := newFixture(t)
	f.add("codex")
	p, err := Open(context.Background(), f.path, f.store, Options{Logger: quiet, PollInterval: 5 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { p.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()

	waitFor := func(what string, cond func() bool) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for !cond() {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s", what)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}

	ch := p.Changed()
	f.add("hermes")
	waitFor("reload after AddToken", func() bool { _, ok := p.PrincipalByLabel("hermes"); return ok })
	if !fired(ch) {
		t.Error("no change signal")
	}

	if err := os.Remove(f.path); err != nil {
		t.Fatal(err)
	}
	waitFor("deny after removal", func() bool { return !p.Valid() })

	f.add("codex")
	waitFor("valid again", p.Valid)

	// SIGHUP forces a reload even though the file is unchanged.
	ch = p.Changed()
	waitFor("SIGHUP reload", func() bool {
		_ = syscall.Kill(os.Getpid(), syscall.SIGHUP)
		time.Sleep(10 * time.Millisecond)
		return fired(ch)
	})
}

func TestConcurrentAccess(t *testing.T) {
	f := newFixture(t)
	f.add("codex")
	p := f.open()
	c, _ := p.PrincipalByLabel("codex")
	ctx := context.Background()
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range 50 {
				task := int64(i*100 + j + 1)
				_ = p.GrantAuto(ctx, c.ID, task, []core.Grant{core.GrantReview}, core.GrantSourceAddressed)
				_ = p.Has(c.ID, task, core.GrantReview)
				_, _ = p.Tasks(c.ID, core.GrantReview)
				_ = fired(p.Changed())
				if j%10 == 0 {
					_ = p.Reload(ctx)
				}
			}
		}()
	}
	wg.Wait()
	if _, ids := p.Tasks(c.ID, core.GrantReview); len(ids) != 400 {
		t.Errorf("tasks = %d", len(ids))
	}
}
