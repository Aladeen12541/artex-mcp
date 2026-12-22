package artexdb

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	sqlfiles "artex-mcp/deploy/sql"
	"artex-mcp/internal/config"
)

// --- queries -----------------------------------------------------------------

func TestQueriesFilterByTask(t *testing.T) {
	where := regexp.MustCompile(`\bWHERE [a-z]\.task_id = \$1\b`)
	relation := regexp.MustCompile(`\b(?:FROM|JOIN)\s+(\S+)(?:\s+([a-z])\b)?`)
	checked := 0
	for name, q := range perTaskQueries {
		if !where.MatchString(q) {
			t.Errorf("%s: no top-level filter on task_id = $1", name)
		}
		for _, m := range relation.FindAllStringSubmatch(q, -1) {
			rel, alias := m[1], m[2]
			if rel == "LATERAL" {
				continue
			}
			if !strings.HasPrefix(rel, "brain_ro.") || alias == "" {
				t.Errorf("%s: reads %q outside the brain_ro views or without an alias", name, rel)
				continue
			}
			// Every view read is tied to the caller's task, directly or
			// through a correlation with a row that is.
			bound := regexp.MustCompile(`\b` + alias + `\.task_id = (\$1|[a-z]\.task_id)\b|\b[a-z]\.task_id = ` + alias + `\.task_id\b`)
			if !bound.MatchString(q) {
				t.Errorf("%s: %s %s is not bound to the task", name, rel, alias)
			}
			checked++
		}
	}
	if checked < 13 {
		t.Errorf("only %d view reads checked", checked)
	}
	if len(perTaskQueries) != 10 {
		t.Errorf("perTaskQueries has %d entries; add new queries to it", len(perTaskQueries))
	}
}

// allowedColumns is every column of ARTEX's tables the views may read.
// Anything else (sealed columns, unclaim_token, activity.detail except its
// size, activity.metadata, planner_progress.reason and fingerprint, finding
// texts) is refused by default.
var allowedColumns = map[string][]string{
	"tasks": {"id", "exploration_id", "name", "description", "goal", "status", "paused", "queued", "task_mode",
		"end_reason", "turbo", "target_gate", "coverage_enabled", "timeout_seconds", "deadline_at", "first_run_at",
		"completed_at", "archived_at", "created_at", "updated_at", "deleted_at"},
	"explorations":     {"id", "status", "round_no"},
	"planner_progress": {"exploration_id", "state", "failures", "next_check_at", "updated_at"},
	"exploration_nodes": {"id", "exploration_id", "kind", "payload", "priority", "state", "origin", "owner",
		"blocked_reason", "delete_reason", "content_version", "cold_since_round", "created_at", "updated_at",
		"completed_at", "last_heartbeat_at"},
	"exploration_edges": {"exploration_id", "src_id", "dst_id", "rel", "created_at"},
	"activity": {"id", "exploration_id", "node_id", "worker", "kind", "tool", "tool_use_id", "is_error", "summary",
		"main_seg", "input_tokens", "output_tokens", "cache_read_tokens", "cache_write_tokens", "created_at"},
	"findings": {"task_id", "id", "node_id", "vulnclass", "name", "severity", "status", "report_state",
		"verification_status", "poe_level", "evidence_version", "report_evidence_version", "created_at"},
}

func stripSQLComments(s string) string {
	return regexp.MustCompile(`(?m)--.*$`).ReplaceAllString(s, "")
}

func TestBrainROViewsEnumerateAllowedColumns(t *testing.T) {
	body := stripSQLComments(sqlfiles.BrainRO)
	views := regexp.MustCompile(`(?s)CREATE VIEW (brain_ro\.[a-z_]+)(.*?);`).FindAllStringSubmatch(body, -1)
	var names []string
	checked := 0
	for _, v := range views {
		name, def := v[1], v[2]
		names = append(names, name)
		if !strings.Contains(def, "WITH (security_barrier = true)") {
			t.Errorf("%s is not a security barrier", name)
		}
		if !strings.Contains(def, "deleted_at IS NULL") {
			t.Errorf("%s does not hide deleted tasks", name)
		}
		if !regexp.MustCompile(`\btask_id\b`).MatchString(def) {
			t.Errorf("%s has no task_id column", name)
		}
		if strings.Contains(def, "*") {
			t.Errorf("%s selects with *", name)
		}
		tables := map[string]string{}
		for _, m := range regexp.MustCompile(`\b(?:FROM|JOIN) public\.([a-z_]+) ([a-z])\b`).FindAllStringSubmatch(def, -1) {
			if _, ok := allowedColumns[m[1]]; !ok {
				t.Errorf("%s reads table %s", name, m[1])
			}
			tables[m[2]] = m[1]
		}
		if n := strings.Count(def, "public."); n != len(tables) {
			t.Errorf("%s: %d table references, %d understood", name, n, len(tables))
		}
		// The activity detail is only measured, never read.
		def = strings.ReplaceAll(def, "octet_length(a.detail)", "")
		for _, m := range regexp.MustCompile(`\b([a-z])\.([a-z_]+)\b`).FindAllStringSubmatch(def, -1) {
			table, ok := tables[m[1]]
			if !ok {
				t.Errorf("%s: unknown alias in %s", name, m[0])
				continue
			}
			if !slices.Contains(allowedColumns[table], m[2]) {
				t.Errorf("%s reads %s.%s, which is not allowed", name, table, m[2])
			}
			checked++
		}
	}
	if checked < 80 {
		t.Errorf("only %d column references checked", checked)
	}
	want := []string{"brain_ro.tasks", "brain_ro.planner_progress", "brain_ro.nodes", "brain_ro.edges", "brain_ro.activity", "brain_ro.findings"}
	if !slices.Equal(names, want) {
		t.Errorf("views = %v, want %v", names, want)
	}
	for _, s := range []string{
		"default_transaction_read_only = on", "statement_timeout = '5s'", "CONNECTION LIMIT 4", "search_path = brain_ro",
		"REVOKE ALL ON SCHEMA brain_ro FROM PUBLIC", "GRANT SELECT ON ALL TABLES IN SCHEMA brain_ro TO artex_brain_ro",
		"BEGIN;", "COMMIT;",
	} {
		if !strings.Contains(body, s) {
			t.Errorf("brain_ro.sql lacks %q", s)
		}
	}
	if strings.Contains(strings.ToUpper(body), "PASSWORD") {
		t.Error("brain_ro.sql must not set a password")
	}
	drop := stripSQLComments(sqlfiles.BrainRODrop)
	for _, s := range []string{"DROP SCHEMA IF EXISTS brain_ro CASCADE", "DROP ROLE artex_brain_ro", "BEGIN;", "COMMIT;"} {
		if !strings.Contains(drop, s) {
			t.Errorf("brain_ro_drop.sql lacks %q", s)
		}
	}
}

// --- pool --------------------------------------------------------------------

type fakeConn struct {
	id     int
	closed atomic.Bool
}

func (c *fakeConn) Close(context.Context) error { c.closed.Store(true); return nil }
func (c *fakeConn) IsClosed() bool              { return c.closed.Load() }

type dialer struct {
	mu   sync.Mutex
	n    int
	fail error
}

func (d *dialer) dial(ctx context.Context) (*fakeConn, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.fail != nil {
		return nil, d.fail
	}
	d.n++
	return &fakeConn{id: d.n}, nil
}

func (d *dialer) dials() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.n
}

type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func newTestPool(max int) (*pool[*fakeConn], *dialer, *clock) {
	d := &dialer{}
	clk := &clock{now: time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)}
	return newPool(d.dial, max, time.Minute, clk.Now), d, clk
}

func mustAcquire(t *testing.T, p *pool[*fakeConn]) *fakeConn {
	t.Helper()
	c, err := p.acquire(context.Background())
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	return c
}

func TestPoolReusesMostRecentIdleConnection(t *testing.T) {
	p, d, _ := newTestPool(3)
	a, b := mustAcquire(t, p), mustAcquire(t, p)
	p.release(a, true)
	p.release(b, true)
	if c := mustAcquire(t, p); c != b {
		t.Errorf("got conn %d, want the most recently released %d", c.id, b.id)
	}
	if c := mustAcquire(t, p); c != a {
		t.Errorf("got conn %d, want %d", c.id, a.id)
	}
	if d.dials() != 2 {
		t.Errorf("dials = %d, want 2", d.dials())
	}
}

func TestPoolWaitsForAFreeSlot(t *testing.T) {
	p, d, _ := newTestPool(2)
	a, _ := mustAcquire(t, p), mustAcquire(t, p)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := p.acquire(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("acquire on a full pool = %v, want deadline exceeded", err)
	}

	got := make(chan *fakeConn)
	go func() {
		c, err := p.acquire(context.Background())
		if err != nil {
			t.Error(err)
		}
		got <- c
	}()
	p.release(a, true)
	if c := <-got; c != a {
		t.Errorf("waiter got conn %d, want %d", c.id, a.id)
	}
	if d.dials() != 2 {
		t.Errorf("dials = %d, want 2", d.dials())
	}
}

func TestPoolDiscardsBrokenStaleAndClosedConnections(t *testing.T) {
	p, d, clk := newTestPool(1)

	a := mustAcquire(t, p)
	p.release(a, false)
	if !a.IsClosed() {
		t.Error("a connection released as broken was not closed")
	}
	b := mustAcquire(t, p) // the slot was freed
	if b == a || d.dials() != 2 {
		t.Fatalf("broken connection reused (dials %d)", d.dials())
	}

	p.release(b, true)
	clk.add(time.Minute + time.Second)
	c := mustAcquire(t, p)
	if c == b || !b.IsClosed() {
		t.Error("a connection idle for longer than maxIdle was reused or left open")
	}

	p.release(c, true)
	_ = c.Close(context.Background()) // the server went away
	if e := mustAcquire(t, p); e == c {
		t.Error("a closed idle connection was reused")
	}
	if d.dials() != 4 {
		t.Errorf("dials = %d, want 4", d.dials())
	}
}

func TestPoolDialFailureFreesTheSlot(t *testing.T) {
	p, d, _ := newTestPool(1)
	boom := errors.New("connection refused")
	d.fail = boom
	if _, err := p.acquire(context.Background()); !errors.Is(err, boom) {
		t.Fatalf("acquire = %v, want the dial error", err)
	}
	d.mu.Lock()
	d.fail = nil
	d.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := p.acquire(ctx); err != nil {
		t.Fatalf("acquire after a failed dial: %v", err)
	}
}

func TestPoolClose(t *testing.T) {
	p, _, _ := newTestPool(2)
	idle, busy := mustAcquire(t, p), mustAcquire(t, p)
	p.release(idle, true)
	p.close()
	p.close()
	if !idle.IsClosed() {
		t.Error("close left an idle connection open")
	}
	if _, err := p.acquire(context.Background()); !errors.Is(err, errPoolClosed) {
		t.Errorf("acquire after close = %v", err)
	}
	p.release(busy, true)
	if !busy.IsClosed() {
		t.Error("a connection released after close was kept open")
	}
}

func TestPoolConcurrentUseStaysWithinLimit(t *testing.T) {
	const max = 3
	p, d, _ := newTestPool(max)
	var inUse, peak atomic.Int32
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			for i := range 50 {
				c, err := p.acquire(context.Background())
				if err != nil {
					t.Error(err)
					return
				}
				n := inUse.Add(1)
				for {
					old := peak.Load()
					if n <= old || peak.CompareAndSwap(old, n) {
						break
					}
				}
				inUse.Add(-1)
				p.release(c, i%10 != 0)
			}
		})
	}
	wg.Wait()
	if peak.Load() > max {
		t.Errorf("%d connections in use at once, limit %d", peak.Load(), max)
	}
	if d.dials() < 1 {
		t.Error("no connection was dialed")
	}
}

// --- resolver and Open -------------------------------------------------------

func quietLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func TestResolverCacheAndErrors(t *testing.T) {
	var dials atomic.Int32
	boom := errors.New("no route to database")
	d := &DB{
		pool: newPool(func(context.Context) (*pgx.Conn, error) {
			dials.Add(1)
			return nil, boom
		}, 1, time.Minute, time.Now),
		log:   quietLogger(),
		tasks: map[int64]int64{9: 42},
	}
	ctx := context.Background()

	if id, ok, err := d.TaskForExploration(ctx, 0); id != 0 || ok || err != nil {
		t.Errorf("exploration 0 = %d %v %v", id, ok, err)
	}
	if id, ok, err := d.TaskForExploration(ctx, 9); id != 42 || !ok || err != nil {
		t.Errorf("cached exploration = %d %v %v", id, ok, err)
	}
	if dials.Load() != 0 {
		t.Fatalf("dialed %d times for answers that need no query", dials.Load())
	}
	if _, ok, err := d.TaskForExploration(ctx, 7); ok || !errors.Is(err, boom) {
		t.Errorf("unreachable database = %v %v, want the dial error", ok, err)
	}
	if _, cached := d.tasks[7]; cached {
		t.Error("a failed lookup was cached")
	}
}

func TestOpenErrorsDoNotLeakTheDSN(t *testing.T) {
	ctx := context.Background()
	const secret = "pw-0123456789-secret"
	cases := map[string]string{
		"unparsable":  "postgres://ro:" + secret + "@%zz/artex",
		"unreachable": "host=" + t.TempDir() + "/missing port=5432 user=ro password=" + secret + " dbname=artex connect_timeout=2",
	}
	for name, dsn := range cases {
		t.Run(name, func(t *testing.T) {
			d, err := Open(ctx, config.NewSecret(dsn), Options{Logger: quietLogger()})
			if err == nil {
				d.Close()
				t.Fatal("Open succeeded")
			}
			if strings.Contains(err.Error(), secret) {
				t.Errorf("error leaks the password: %v", err)
			}
		})
	}
}

// --- setup -------------------------------------------------------------------

// noServer is a valid administrator DSN with nothing behind it: a helper that
// validates its input first fails without trying to connect.
func noServer(t *testing.T) config.Secret {
	return config.NewSecret("host=" + t.TempDir() + "/missing port=5432 user=admin dbname=artex connect_timeout=2")
}

func TestServiceUserValidation(t *testing.T) {
	ctx := context.Background()
	good := config.NewSecret(strings.Repeat("p", 24))
	cases := []struct {
		name, user string
		password   config.Secret
		want       string
	}{
		{"empty name", "   ", good, "required"},
		{"long name", strings.Repeat("ü", 129), good, "128"},
		{"control character", "svc\x07mcp", good, "control"},
		{"break-glass account", " artex ", good, "break-glass"},
		{"short password", "artex-mcp", config.NewSecret(strings.Repeat("p", 15)), "16 to 72"},
		{"long password", "artex-mcp", config.NewSecret(strings.Repeat("p", 73)), "16 to 72"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := CreateServiceUser(ctx, noServer(t), c.user, c.password)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("CreateServiceUser = %v, want an error about %q", err, c.want)
			}
		})
	}
	if _, err := DeleteServiceUser(ctx, noServer(t), 1, "ARTEX"); err == nil || !strings.Contains(err.Error(), "break-glass") {
		t.Errorf("DeleteServiceUser(ARTEX) = %v", err)
	}
	if _, err := DeleteServiceUser(ctx, noServer(t), 0, "artex-mcp"); err == nil || !strings.Contains(err.Error(), "id is required") {
		t.Errorf("DeleteServiceUser without an id = %v", err)
	}
	if err := checkUsername("artex-mcp"); err != nil {
		t.Errorf("checkUsername(artex-mcp) = %v", err)
	}
}

func TestReadOnlyPasswordValidation(t *testing.T) {
	ctx := context.Background()
	for name, pw := range map[string]string{
		"short":     "abcdefghijklmno",
		"space":     "abcdefgh ijklmnopq",
		"non-ascii": "abcdefghijklmnopqü",
		"long":      strings.Repeat("a", 129),
		"control":   "abcdefghijklmnop\x00",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ApplyReadOnlyRole(ctx, noServer(t), 0, config.NewSecret(pw))
			if err == nil || !strings.Contains(err.Error(), "printable ASCII") {
				t.Errorf("ApplyReadOnlyRole = %v", err)
			}
		})
	}
}

// The drop names the role it may drop: without an OID it drops nothing.
func TestDropReadOnlyRoleNeedsOID(t *testing.T) {
	if dropped, err := DropReadOnlyRole(context.Background(), noServer(t), 0); dropped || err == nil || !strings.Contains(err.Error(), "OID is required") {
		t.Errorf("DropReadOnlyRole without an OID = %v, %v", dropped, err)
	}
}

func TestAdminDSNErrorsDoNotLeak(t *testing.T) {
	ctx := context.Background()
	const secret = "admin-pw-9876543210"
	dsn := config.NewSecret("postgres://artex:" + secret + "@%zz/artex")
	_, createErr := CreateServiceUser(ctx, dsn, "artex-mcp", config.NewSecret(strings.Repeat("p", 20)))
	_, deleteErr := DeleteServiceUser(ctx, dsn, 7, "artex-mcp")
	_, applyErr := ApplyReadOnlyRole(ctx, dsn, 0, config.NewSecret(strings.Repeat("r", 20)))
	_, dropErr := DropReadOnlyRole(ctx, dsn, 16384)
	errs := []error{createErr, applyErr, dropErr, deleteErr}
	for i, err := range errs {
		if err == nil || strings.Contains(err.Error(), secret) {
			t.Errorf("call %d: %v", i, err)
		}
	}
}

// TestSCRAMVerifier checks the verifier against the exchange in RFC 7677 §3
// (user "user", password "pencil"), verifying the client proof and computing
// the server signature the way PostgreSQL does from a stored verifier.
func TestSCRAMVerifier(t *testing.T) {
	b64 := base64.StdEncoding
	salt, _ := b64.DecodeString("W22ZaJ0SNY7soEsUEjb6gQ==")
	v, err := scramVerifier("pencil", salt, 4096)
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`^SCRAM-SHA-256\$4096:W22ZaJ0SNY7soEsUEjb6gQ==\$([^:]+):(.+)$`).FindStringSubmatch(v)
	if m == nil {
		t.Fatalf("verifier %q has the wrong shape", v)
	}
	storedKey, _ := b64.DecodeString(m[1])
	serverKey, _ := b64.DecodeString(m[2])

	const nonce = "rOprNGfwEbeRWgbNEkqO%hvYDpWUa2RaTCAfuxFIlj)hNlF$k0"
	authMessage := "n=user,r=rOprNGfwEbeRWgbNEkqO," +
		"r=" + nonce + ",s=W22ZaJ0SNY7soEsUEjb6gQ==,i=4096," +
		"c=biws,r=" + nonce
	proof, _ := b64.DecodeString("dHzbZapWIk4jUhN+Ute9ytag9zjfMHgsqmmiz7AndVQ=")
	clientSig := hmacSHA256(storedKey, authMessage)
	clientKey := make([]byte, len(proof))
	for i := range proof {
		clientKey[i] = proof[i] ^ clientSig[i]
	}
	if sum := sha256.Sum256(clientKey); !hmac.Equal(sum[:], storedKey) {
		t.Error("the RFC 7677 client proof does not verify against StoredKey")
	}
	if got := b64.EncodeToString(hmacSHA256(serverKey, authMessage)); got != "6rriTRBi23WpRR/wtup+mMhUZUn/dB5nLTJRsjl95G4=" {
		t.Errorf("server signature = %s", got)
	}

	other, _ := scramVerifier("pencil", []byte("another salt 123"), 4096)
	if other == v {
		t.Error("different salts gave the same verifier")
	}
}
