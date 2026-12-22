package turnlog

import (
	"context"
	"database/sql"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"artex-mcp/internal/auth"
	"artex-mcp/internal/core"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

// clock is a settable test clock.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) Set(t time.Time) {
	c.mu.Lock()
	c.t = t
	c.mu.Unlock()
}

var t0 = time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)

// privateDir returns an owner-only temporary directory (t.TempDir honours
// the umask, which may leave it group-accessible).
func privateDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func openAt(t *testing.T, path string, c *clock) *Store {
	t.Helper()
	s, err := Open(context.Background(), path, Options{Now: c.Now, Logger: quiet})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func newStore(t *testing.T) (*Store, *clock, string) {
	t.Helper()
	c := &clock{t: t0}
	path := filepath.Join(t.TempDir(), "data", "turnlog.db")
	return openAt(t, path, c), c, path
}

const pid = "p_0123456789abcdef01234567"

func turn(task int64, ended time.Time) core.TurnRecord {
	return core.TurnRecord{
		TaskID: task, SessionID: "exp7-worker-i12", Seq: 1, PrincipalID: pid, RouteKind: "agent",
		StartedAt: ended.Add(-time.Second), EndedAt: ended, Outcome: core.OutcomeAnswered,
		PromptTokens: 100, CompletionTokens: 20,
	}
}

func action(task int64, ts time.Time, decision string) core.ActionRecord {
	return core.ActionRecord{TS: ts, PrincipalID: pid, Operation: "brain_claim", TaskID: task, Decision: decision, Outcome: "ok"}
}

func mode(t *testing.T, path string) os.FileMode {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Mode().Perm()
}

func TestFilesAreOwnerOnly(t *testing.T) {
	s, _, path := newStore(t)
	ctx := context.Background()
	if err := s.RecordTurn(ctx, turn(1, t0)); err != nil {
		t.Fatal(err)
	}
	if m := mode(t, filepath.Dir(path)); m != 0o700 {
		t.Errorf("dir mode %o", m)
	}
	for _, f := range []string{path, path + "-wal", path + "-shm", path + ".lock"} {
		if m := mode(t, f); m != 0o600 {
			t.Errorf("%s mode %o", filepath.Base(f), m)
		}
	}
}

func TestOpenRefusals(t *testing.T) {
	ctx := context.Background()
	loose := filepath.Join(t.TempDir(), "loose")
	if err := os.Mkdir(loose, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(loose, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(ctx, filepath.Join(loose, "t.db"), Options{Logger: quiet}); err == nil || !strings.Contains(err.Error(), "0700") {
		t.Errorf("loose directory: %v", err)
	}

	dir := privateDir(t)
	target := filepath.Join(dir, "real.db")
	if err := os.WriteFile(target, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.db")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(ctx, link, Options{Logger: quiet}); err == nil {
		t.Error("symlinked database accepted")
	}
	for _, bad := range []string{"", filepath.Join(dir, "x.db?mode=memory"), filepath.Join(dir, "x#.db")} {
		if _, err := Open(ctx, bad, Options{Logger: quiet}); err == nil {
			t.Errorf("path %q accepted", bad)
		}
	}

	// A pre-existing loose database file is tightened.
	existing := filepath.Join(dir, "old.db")
	if err := os.WriteFile(existing, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	s, err := Open(ctx, existing, Options{Logger: quiet})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if m := mode(t, existing); m != 0o600 {
		t.Errorf("existing file mode %o", m)
	}
}

func TestSingleServerAndAdminHandle(t *testing.T) {
	s, _, path := newStore(t)
	ctx := context.Background()
	if _, err := Open(ctx, path, Options{Logger: quiet}); err == nil || !strings.Contains(err.Error(), "in use") {
		t.Fatalf("second server open: %v", err)
	}
	adm, err := OpenAdmin(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer adm.Close()
	g := auth.AutoGrant{PrincipalID: pid, TaskID: 3, Grant: core.GrantReview, Source: core.GrantSourceCreator, GrantedAt: t0}
	if err := s.SaveAutoGrants(ctx, []auth.AutoGrant{g}); err != nil {
		t.Fatal(err)
	}
	if err := adm.DeleteAutoGrants(ctx, pid, 3, nil); err != nil {
		t.Fatal(err)
	}
	if gs, _ := s.LoadAutoGrants(ctx); len(gs) != 0 {
		t.Error("admin delete not visible to the server handle")
	}
	sum, err := s.Summary(ctx)
	if err != nil || sum.RunsInterrupted != 0 {
		t.Errorf("admin handle disturbed runs: %+v %v", sum, err)
	}
}

func TestInterruptedRunIsMarked(t *testing.T) {
	c := &clock{t: t0}
	path := filepath.Join(privateDir(t), "turnlog.db")
	s, err := Open(context.Background(), path, Options{Now: c.Now, Logger: quiet})
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a crash: no clean Close.
	s.db.Close()
	s.lock.Close()

	c.Set(t0.Add(time.Hour))
	s2 := openAt(t, path, c)
	sum, err := s2.Summary(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if sum.RunsInterrupted != 1 || !sum.LastInterrupted.Equal(t0) {
		t.Fatalf("interrupted = %d at %v", sum.RunsInterrupted, sum.LastInterrupted)
	}
	// A clean shutdown is not marked.
	s2.Close()
	s3 := openAt(t, path, c)
	if sum, _ := s3.Summary(context.Background()); sum.RunsInterrupted != 1 {
		t.Errorf("clean shutdown marked as interrupted: %d", sum.RunsInterrupted)
	}
}

func TestRecordValidation(t *testing.T) {
	s, _, _ := newStore(t)
	ctx := context.Background()
	badTurns := map[string]func(*core.TurnRecord){
		"route kind":     func(r *core.TurnRecord) { r.RouteKind = "agent:claude" },
		"outcome":        func(r *core.TurnRecord) { r.Outcome = "upstream error: 401 bad key" },
		"principal":      func(r *core.TurnRecord) { r.PrincipalID = "claude-code" },
		"negative tok":   func(r *core.TurnRecord) { r.PromptTokens = -1 },
		"negative task":  func(r *core.TurnRecord) { r.TaskID = -1 },
		"zero end":       func(r *core.TurnRecord) { r.EndedAt = time.Time{} },
		"zero start":     func(r *core.TurnRecord) { r.StartedAt = time.Time{} },
		"huge tokens":    func(r *core.TurnRecord) { r.CompletionTokens = 1 << 50 },
		"negative seq":   func(r *core.TurnRecord) { r.Seq = -2 },
		"empty outcome":  func(r *core.TurnRecord) { r.Outcome = "" },
		"empty route kd": func(r *core.TurnRecord) { r.RouteKind = "" },
	}
	for name, mut := range badTurns {
		r := turn(1, t0)
		mut(&r)
		if err := s.RecordTurn(ctx, r); err == nil {
			t.Errorf("turn %s accepted", name)
		}
	}
	badActions := map[string]func(*core.ActionRecord){
		"free text op":      func(a *core.ActionRecord) { a.Operation = "brain_reply with args {..}" },
		"free text outcome": func(a *core.ActionRecord) { a.Outcome = "connection refused" },
		"decision":          func(a *core.ActionRecord) { a.Decision = "maybe" },
		"principal":         func(a *core.ActionRecord) { a.PrincipalID = "p_XYZ" },
		"zero ts":           func(a *core.ActionRecord) { a.TS = time.Time{} },
		"negative task":     func(a *core.ActionRecord) { a.TaskID = -3 },
	}
	for name, mut := range badActions {
		a := action(1, t0, "allow")
		mut(&a)
		if err := s.RecordAction(ctx, a); err == nil {
			t.Errorf("action %s accepted", name)
		}
	}

	// Valid records, including an unauthenticated deny and an odd session id.
	odd := turn(2, t0)
	odd.SessionID = "exp2-worker-i3 <script>"
	odd.PrincipalID = ""
	odd.RouteKind = "upstream"
	odd.Outcome = core.OutcomeUpstreamed
	if err := s.RecordTurn(ctx, odd); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordAction(ctx, core.ActionRecord{TS: t0, Operation: "artex_task_list", Decision: "deny", Outcome: "unauthenticated"}); err != nil {
		t.Fatal(err)
	}
	got, err := s.RecentTurns(ctx, 2, 10)
	if err != nil || len(got) != 1 || got[0].SessionID != InvalidSession {
		t.Fatalf("RecentTurns = %+v, %v", got, err)
	}
}

func TestRecentAndStats(t *testing.T) {
	s, _, _ := newStore(t)
	ctx := context.Background()
	for i := range 5 {
		r := turn(9, t0.Add(time.Duration(i)*time.Minute))
		r.Seq = i
		if i == 4 {
			r.RouteKind, r.Outcome, r.PrincipalID, r.UsageEstimated = "upstream", core.OutcomeUpstreamed, "", true
		}
		if err := s.RecordTurn(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.RecordTurn(ctx, turn(10, t0)); err != nil {
		t.Fatal(err)
	}
	for i, d := range []string{"allow", "deny", "allow"} {
		if err := s.RecordAction(ctx, action(9, t0.Add(time.Duration(i)*time.Second), d)); err != nil {
			t.Fatal(err)
		}
	}
	recent, err := s.RecentTurns(ctx, 9, 2)
	if err != nil || len(recent) != 2 || recent[0].Seq != 4 || recent[1].Seq != 3 {
		t.Fatalf("RecentTurns = %+v, %v", recent, err)
	}
	if recent[0].StartedAt.Location() != time.UTC || !recent[0].EndedAt.Equal(t0.Add(4*time.Minute)) || !recent[0].UsageEstimated {
		t.Errorf("round trip = %+v", recent[0])
	}
	acts, err := s.RecentActions(ctx, 9, 0)
	if err != nil || len(acts) != 3 || acts[0].Decision != "allow" || !acts[0].TS.Equal(t0.Add(2*time.Second)) {
		t.Fatalf("RecentActions = %+v, %v", acts, err)
	}
	st, err := s.TaskStats(ctx, 9)
	if err != nil {
		t.Fatal(err)
	}
	if st.Turns != 5 || st.ByRoute["agent"] != 4 || st.ByRoute["upstream"] != 1 || st.ByOutcome[core.OutcomeAnswered] != 4 ||
		st.PromptTokens != 500 || st.CompletionTokens != 100 || st.EstimatedTurns != 1 || st.Actions != 3 || st.DeniedActions != 1 ||
		!st.FirstTurn.Equal(t0.Add(-time.Second)) || !st.LastTurn.Equal(t0.Add(4*time.Minute)) || !st.PartialBefore.IsZero() {
		t.Errorf("TaskStats = %+v", st)
	}
	if empty, err := s.TaskStats(ctx, 404); err != nil || empty.Turns != 0 || empty.Actions != 0 {
		t.Errorf("empty stats = %+v, %v", empty, err)
	}
}

func TestRetention(t *testing.T) {
	s, c, _ := newStore(t)
	ctx := context.Background()
	retention := 30 * 24 * time.Hour
	now := t0.Add(60 * 24 * time.Hour)
	cutoff := now.Add(-retention)

	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	// Retention keys on the end time: this turn started before the cutoff
	// but ended exactly at it, so it stays.
	atCutoff := turn(1, cutoff)
	atCutoff.StartedAt = cutoff.Add(-time.Hour)
	must(s.RecordTurn(ctx, atCutoff))
	must(s.RecordTurn(ctx, turn(1, cutoff.Add(-time.Millisecond))))
	must(s.RecordTurn(ctx, turn(2, cutoff.Add(-48*time.Hour))))
	must(s.RecordAction(ctx, action(1, cutoff, "allow")))
	must(s.RecordAction(ctx, action(1, cutoff.Add(-time.Millisecond), "deny")))
	must(s.SaveRoute(ctx, core.RouteOverride{TaskID: 1, Role: core.RolePlanner, Route: "agent:claude", SetAt: cutoff.Add(-90 * 24 * time.Hour)}))
	must(s.SaveAutoGrants(ctx, []auth.AutoGrant{{PrincipalID: pid, TaskID: 1, Grant: core.GrantSession, Source: core.GrantSourceAddressed, GrantedAt: cutoff.Add(-90 * 24 * time.Hour)}}))

	c.Set(now)
	res, err := s.Cleanup(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res.Turns != 2 || res.Actions != 1 || !res.Cutoff.Equal(cutoff) {
		t.Fatalf("cleanup = %+v", res)
	}
	st1, _ := s.TaskStats(ctx, 1)
	if st1.Turns != 1 || st1.Actions != 1 || !st1.PartialBefore.Equal(cutoff.Add(-time.Millisecond)) {
		t.Errorf("task 1 after cleanup = %+v", st1)
	}
	st2, _ := s.TaskStats(ctx, 2)
	if st2.Turns != 0 || !st2.PartialBefore.Equal(cutoff.Add(-48*time.Hour)) {
		t.Errorf("task 2 after cleanup = %+v", st2)
	}
	if routes, _ := s.LoadRoutes(ctx); len(routes) != 1 {
		t.Error("retention removed a route override")
	}
	if gs, _ := s.LoadAutoGrants(ctx); len(gs) != 1 {
		t.Error("retention removed a grant")
	}
	sum, err := s.Summary(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Turns != 1 || sum.Actions != 1 || !sum.Oldest.Equal(cutoff) || !sum.Newest.Equal(cutoff) || !sum.LastCleanup.Equal(now) || sum.CleanupErr != nil || sum.Retention != retention {
		t.Errorf("summary = %+v", sum)
	}

	// Partial-history markers expire one retention period later.
	c.Set(now.Add(retention + 49*time.Hour))
	if _, err := s.Cleanup(ctx); err != nil {
		t.Fatal(err)
	}
	if st2, _ := s.TaskStats(ctx, 2); !st2.PartialBefore.IsZero() {
		t.Errorf("stale marker kept: %+v", st2)
	}

	// A failed cleanup is reported until the next success.
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := s.Cleanup(cancelled); err == nil {
		t.Fatal("cleanup with a cancelled context succeeded")
	}
	if sum, _ := s.Summary(ctx); sum.CleanupErr == nil {
		t.Error("cleanup failure not reported")
	}
	if _, err := s.Cleanup(ctx); err != nil {
		t.Fatal(err)
	}
	if sum, _ := s.Summary(ctx); sum.CleanupErr != nil {
		t.Error("cleanup failure not cleared")
	}
}

func TestRunCleansUpAndBeats(t *testing.T) {
	c := &clock{t: t0}
	path := filepath.Join(privateDir(t), "turnlog.db")
	s, err := Open(context.Background(), path, Options{Now: c.Now, Logger: quiet, CleanupInterval: 5 * time.Millisecond, Heartbeat: 2 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.Run(ctx); close(done) }()
	if err := s.RecordTurn(context.Background(), turn(1, t0)); err != nil {
		t.Fatal(err)
	}
	c.Set(t0.Add(31 * 24 * time.Hour))
	deadline := time.Now().Add(5 * time.Second)
	for {
		sum, err := s.Summary(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if sum.Turns == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("Run did not clean up")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done
	var lastSeen int64
	if err := s.db.QueryRow(`SELECT last_seen FROM runs WHERE id = ?`, s.runID).Scan(&lastSeen); err != nil || lastSeen != ms(c.Now()) {
		t.Errorf("heartbeat last_seen = %d, %v", lastSeen, err)
	}
}

func TestRoutes(t *testing.T) {
	s, _, _ := newStore(t)
	ctx := context.Background()
	bad := []core.RouteOverride{
		{TaskID: 0, Role: core.RolePlanner, Route: "agent"},
		{TaskID: 1, Role: core.RoleConv, Route: "agent"},
		{TaskID: 1, Role: core.RolePlanner, Route: "agent:Claude Code"},
		{TaskID: 1, Role: core.RolePlanner, Route: "default"},
		{TaskID: 1, Role: core.RolePlanner, Route: "agent", OnAbsent: "later"},
		{TaskID: 1, Role: "", Route: "agent", OnAbsent: core.AbsentWait},
		{TaskID: 1, Role: "", OnAbsent: ""},
		{TaskID: 1, Role: core.RolePlanner},
		{TaskID: 1, Role: core.RolePlanner, Route: "agent", SetBy: "someone"},
	}
	for _, r := range bad {
		if err := s.SaveRoute(ctx, r); err == nil {
			t.Errorf("SaveRoute(%+v) accepted", r)
		}
	}
	at := t0.Add(time.Minute)
	good := []core.RouteOverride{
		{TaskID: 1, Role: core.RolePlanner, Route: "agent:claude-code", SetBy: pid, SetAt: at},
		{TaskID: 1, Role: core.RoleWorker, Route: core.RouteUpstream, SetBy: pid, SetAt: at},
		{TaskID: 1, Role: "", OnAbsent: core.AbsentWait, SetBy: pid, SetAt: at},
		{TaskID: 2, Role: core.RoleGoals, Route: core.RouteAgent, OnAbsent: core.AbsentFail, SetBy: pid, SetAt: at},
	}
	for _, r := range good {
		if err := s.SaveRoute(ctx, r); err != nil {
			t.Fatalf("SaveRoute(%+v): %v", r, err)
		}
	}
	// Upsert replaces.
	if err := s.SaveRoute(ctx, core.RouteOverride{TaskID: 1, Role: core.RoleWorker, Route: core.RouteAgent, SetBy: pid, SetAt: at}); err != nil {
		t.Fatal(err)
	}
	routes, err := s.LoadRoutes(ctx)
	if err != nil || len(routes) != 4 {
		t.Fatalf("LoadRoutes = %+v, %v", routes, err)
	}
	if routes[0].Role != "" || routes[0].OnAbsent != core.AbsentWait || !routes[0].SetAt.Equal(at) {
		t.Errorf("first route = %+v", routes[0])
	}
	if i := slices.IndexFunc(routes, func(r core.RouteOverride) bool { return r.TaskID == 1 && r.Role == core.RoleWorker }); i < 0 || routes[i].Route != core.RouteAgent {
		t.Error("upsert")
	}
	if err := s.DeleteRoute(ctx, 1, core.RolePlanner); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteRoute(ctx, 1, core.RolePlanner); err != nil {
		t.Fatal("deleting a missing route failed")
	}
	if err := s.DeleteTaskRoutes(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if routes, _ := s.LoadRoutes(ctx); len(routes) != 1 || routes[0].TaskID != 2 {
		t.Errorf("after deletes = %+v", routes)
	}
}

func TestGrantStore(t *testing.T) {
	s, _, _ := newStore(t)
	ctx := context.Background()
	other := "p_fedcba9876543210fedcba98"
	g := func(p string, task int64, gr core.Grant, src string) auth.AutoGrant {
		return auth.AutoGrant{PrincipalID: p, TaskID: task, Grant: gr, Source: src, GrantedAt: t0}
	}
	bad := []auth.AutoGrant{
		g("claude", 1, core.GrantReview, core.GrantSourceAddressed),
		g(pid, 0, core.GrantReview, core.GrantSourceAddressed),
		g(pid, 1, "admin", core.GrantSourceAddressed),
		g(pid, 1, core.GrantReview, core.GrantSourceToken),
		{PrincipalID: pid, TaskID: 1, Grant: core.GrantReview, Source: core.GrantSourceCreator},
	}
	for _, b := range bad {
		if err := s.SaveAutoGrants(ctx, []auth.AutoGrant{g(pid, 5, core.GrantReview, core.GrantSourceCreator), b}); err == nil {
			t.Errorf("SaveAutoGrants(%+v) accepted", b)
		}
	}
	if gs, _ := s.LoadAutoGrants(ctx); len(gs) != 0 {
		t.Fatal("a rejected batch was partly stored")
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(s.SaveAutoGrants(ctx, []auth.AutoGrant{
		g(pid, 1, core.GrantSession, core.GrantSourceAddressed),
		g(pid, 1, core.GrantReview, core.GrantSourceAddressed),
		g(pid, 2, core.GrantOperator, core.GrantSourceCreator),
		g(other, 1, core.GrantReview, core.GrantSourceCreator),
	}))
	// A duplicate keeps the original source and time.
	dup := g(pid, 1, core.GrantReview, core.GrantSourceCreator)
	dup.GrantedAt = t0.Add(time.Hour)
	must(s.SaveAutoGrants(ctx, []auth.AutoGrant{dup}))
	gs, err := s.LoadAutoGrants(ctx)
	if err != nil || len(gs) != 4 {
		t.Fatalf("LoadAutoGrants = %+v, %v", gs, err)
	}
	i := slices.IndexFunc(gs, func(x auth.AutoGrant) bool {
		return x.PrincipalID == pid && x.TaskID == 1 && x.Grant == core.GrantReview
	})
	if i < 0 || gs[i].Source != core.GrantSourceAddressed || !gs[i].GrantedAt.Equal(t0) {
		t.Errorf("duplicate overwrote the first grant: %+v", gs)
	}
	must(s.DeleteAutoGrants(ctx, pid, 1, []core.Grant{core.GrantSession}))
	if gs, _ := s.LoadAutoGrants(ctx); len(gs) != 3 {
		t.Errorf("after grant-specific delete: %d", len(gs))
	}
	must(s.DeleteAutoGrants(ctx, pid, 0, nil))
	gs, _ = s.LoadAutoGrants(ctx)
	if len(gs) != 1 || gs[0].PrincipalID != other {
		t.Errorf("after principal delete: %+v", gs)
	}
	if err := s.DeleteAutoGrants(ctx, pid, -1, nil); err == nil {
		t.Error("negative task accepted")
	}
}

// TestAuthPolicyOverTurnlog wires auth.Policy to the real store.
func TestAuthPolicyOverTurnlog(t *testing.T) {
	s, _, _ := newStore(t)
	ctx := context.Background()
	tokens := filepath.Join(t.TempDir(), "tokens.yaml")
	adm := auth.NewAdmin(tokens, s)
	if _, err := adm.AddToken("claude-code"); err != nil {
		t.Fatal(err)
	}
	p, err := auth.Open(ctx, tokens, s, auth.Options{Logger: quiet})
	if err != nil {
		t.Fatal(err)
	}
	c, _ := p.PrincipalByLabel("claude-code")
	if err := p.GrantAuto(ctx, c.ID, 42, []core.Grant{core.GrantSession, core.GrantReview}, core.GrantSourceAddressed); err != nil {
		t.Fatal(err)
	}
	p2, err := auth.Open(ctx, tokens, s, auth.Options{Logger: quiet})
	if err != nil {
		t.Fatal(err)
	}
	if !p2.Has(c.ID, 42, core.GrantSession) {
		t.Fatal("automatic grant not persisted in turnlog")
	}
	if err := adm.Ungrant(ctx, "claude-code", "42"); err != nil {
		t.Fatal(err)
	}
	if err := p2.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	if p2.Has(c.ID, 42, core.GrantSession) || p2.Has(c.ID, 42, core.GrantReview) {
		t.Fatal("ungrant did not remove the automatic grant")
	}
}

// A refused tool call keeps the JSON pointer of the argument at fault, and
// nothing that is not a property name or an index.
func TestRefusalsKeepOnlyTheArgumentPath(t *testing.T) {
	s, _, _ := newStore(t)
	ctx := context.Background()
	refusal := core.ActionRecord{TS: t0, PrincipalID: pid, Operation: "artex_task", Decision: "deny", Outcome: "invalid_arguments"}
	for _, path := range []string{"", "/task", "/tool_calls/0/name"} {
		if err := s.RecordRefusal(ctx, refusal, path); err != nil {
			t.Fatalf("path %q: %v", path, err)
		}
	}
	for _, path := range []string{"task", "/Task", "/a b", "/sk-live-0123", "/" + strings.Repeat("a", 65), "/x/", strings.Repeat("/a", 17)} {
		if err := s.RecordRefusal(ctx, refusal, path); err == nil {
			t.Errorf("path %q accepted", path)
		}
	}
	bad := refusal
	bad.Outcome = "validating arguments: x"
	if err := s.RecordRefusal(ctx, bad, "/task"); err == nil {
		t.Error("a free-text outcome was accepted")
	}
	var paths []string
	rows, err := s.db.QueryContext(ctx, `SELECT arg_path FROM actions ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, p)
	}
	if !slices.Equal(paths, []string{"", "/task", "/tool_calls/0/name"}) {
		t.Fatalf("stored paths %q", paths)
	}
}

// A database from before the argument path gains the column on open.
func TestOpenAddsTheArgumentPathColumn(t *testing.T) {
	path := filepath.Join(privateDir(t), "turnlog.db")
	old, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := old.Exec(`CREATE TABLE actions (id INTEGER PRIMARY KEY, ts INTEGER NOT NULL, principal_id TEXT NOT NULL,
		operation_code TEXT NOT NULL, task_id INTEGER NOT NULL, decision_code TEXT NOT NULL, outcome_code TEXT NOT NULL) STRICT;
		INSERT INTO actions (ts, principal_id, operation_code, task_id, decision_code, outcome_code) VALUES (?, '', 'brain_claim', 1, 'allow', 'ok')`,
		t0.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	old.Close()
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	s := openAt(t, path, &clock{t: t0})
	if err := s.RecordRefusal(context.Background(), core.ActionRecord{TS: t0, PrincipalID: pid, Operation: "tools_call",
		Decision: "deny", Outcome: "unknown_tool"}, ""); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM actions WHERE arg_path = ''`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("rows with an empty path: %d, %v", n, err)
	}
}
