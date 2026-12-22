//go:build integration

// Integration tests against PostgreSQL. ARTEX_MCP_TEST_PG_DSN is an
// administrator DSN (the database owner) for a scratch database that holds
// ARTEX's schema (ARTEX's db/schema.sql, then db/migrations/*.sql in order).
// The tests create and drop the role artex_brain_ro and the brain_ro
// schema, and insert and delete their own rows: never point them at a
// database in use.
//
//	ARTEX_MCP_TEST_PG_DSN='host=/path/to/socket user=artex dbname=artex' \
//	  go test -race -tags integration ./internal/artexdb/

package artexdb

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"golang.org/x/crypto/bcrypt"

	sqlfiles "artex-mcp/deploy/sql"
	"artex-mcp/internal/config"
)

func adminDSN(t *testing.T) config.Secret {
	t.Helper()
	dsn := os.Getenv("ARTEX_MCP_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("ARTEX_MCP_TEST_PG_DSN is not set")
	}
	c := adminConn(t, config.NewSecret(dsn))
	var ok bool
	if err := c.QueryRow(context.Background(), `SELECT to_regclass('public.tasks') IS NOT NULL AND to_regclass('public.users') IS NOT NULL`).Scan(&ok); err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Skip("the database has no ARTEX schema")
	}
	return config.NewSecret(dsn)
}

func adminConn(t *testing.T, dsn config.Secret) *pgx.Conn {
	t.Helper()
	c, err := adminConnect(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close(context.Background()) })
	return c
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// roDSN is the administrator DSN's server and database with the read-only
// role's credentials.
func roDSN(t *testing.T, admin config.Secret, password string) config.Secret {
	t.Helper()
	cfg, err := pgx.ParseConfig(admin.Value())
	if err != nil {
		t.Fatal(err)
	}
	q := strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace
	return config.NewSecret(fmt.Sprintf("host='%s' port=%d dbname='%s' user=%s password='%s' sslmode=prefer",
		q(cfg.Host), cfg.Port, q(cfg.Database), sqlfiles.ReadOnlyRole, q(password)))
}

type fixture struct {
	expA, expB, expC                  int64
	taskA, taskB, taskC               int64
	intentA, factA, metGoalA          int64
	waivedGoalA, findingNodeA         int64
	findingA, intentB, factB          int64
	act1A, act2A, actB                int64
	exps, tasks                       []int64
	detail1A, unclaimToken            string
	plannerSecret, activitySecret     string
	activityMeta, findingReportSecret string
}

// insertFixture adds three tasks: A and B live, C deleted.
func insertFixture(t *testing.T, c *pgx.Conn) *fixture {
	t.Helper()
	ctx := context.Background()
	f := &fixture{
		unclaimToken:  "unclaim-" + randomHex(8),
		plannerSecret: "openai: status 401: key sk-" + randomHex(8),
		detail1A:      "tool output with target secret " + randomHex(8),
	}
	f.activitySecret = "provider error sk-" + randomHex(8)
	f.activityMeta = `{"error":"` + f.activitySecret + `"}`
	f.findingReportSecret = "report body " + randomHex(8)
	one := func(q string, args ...any) int64 {
		t.Helper()
		var id int64
		if err := c.QueryRow(ctx, q, args...).Scan(&id); err != nil {
			t.Fatalf("%s: %v", strings.Fields(q)[2], err)
		}
		return id
	}
	task := func(name string, deleted bool) (int64, int64) {
		exp := one(`INSERT INTO explorations (goal) VALUES ($1) RETURNING id`, "goal "+name)
		var del *time.Time
		if deleted {
			now := time.Now()
			del = &now
		}
		id := one(`INSERT INTO tasks (name, description, goal, exploration_id, status, deleted_at)
VALUES ($1, $2, $3, $4, 'running', $5) RETURNING id`, "it-"+name, "description "+name, "goal "+name, exp, del)
		f.exps = append(f.exps, exp)
		f.tasks = append(f.tasks, id)
		return exp, id
	}
	f.expA, f.taskA = task("A", false)
	f.expB, f.taskB = task("B", false)
	f.expC, f.taskC = task("C", true)
	t.Cleanup(func() {
		ctx := context.Background()
		for _, q := range []string{
			`DELETE FROM findings WHERE task_id = ANY($1)`,
			`DELETE FROM tasks WHERE id = ANY($1)`,
		} {
			if _, err := c.Exec(ctx, q, f.tasks); err != nil {
				t.Errorf("cleanup: %v", err)
			}
		}
		if _, err := c.Exec(ctx, `DELETE FROM explorations WHERE id = ANY($1)`, f.exps); err != nil {
			t.Errorf("cleanup: %v", err)
		}
	})

	node := func(exp int64, kind, state, payload string) int64 {
		return one(`INSERT INTO exploration_nodes (exploration_id, kind, payload, priority, state, origin, owner)
VALUES ($1, $2, $3, 3, $4, 'planner', 'worker-1') RETURNING id`, exp, kind, payload, state)
	}
	activity := func(exp int64, nodeID *int64, summary, detail, meta string) int64 {
		return one(`INSERT INTO activity (exploration_id, node_id, worker, kind, tool, tool_use_id, summary, detail, metadata, input_tokens, output_tokens)
VALUES ($1, $2, 'worker-1', 'tool', 'http_request', 'tu-1', $3, $4, $5, 120, 30) RETURNING id`, exp, nodeID, summary, detail, meta)
	}
	edge := func(exp, src int64, rel string, dst int64) {
		if _, err := c.Exec(ctx, `INSERT INTO exploration_edges (exploration_id, src_id, rel, dst_id) VALUES ($1, $2, $3, $4)`, exp, src, rel, dst); err != nil {
			t.Fatal(err)
		}
	}

	f.intentA = node(f.expA, "intent", "running", `{"summary":"probe the login form","not_before":"2026-12-21T10:00:00Z"}`)
	if _, err := c.Exec(ctx, `UPDATE exploration_nodes SET unclaim_token = $1 WHERE id = $2`, f.unclaimToken, f.intentA); err != nil {
		t.Fatal(err)
	}
	f.act1A = activity(f.expA, &f.intentA, "requested /login", f.detail1A, f.activityMeta)
	f.act2A = activity(f.expA, nil, "planner round", "", `{}`)
	f.factA = node(f.expA, "fact", "confirmed", fmt.Sprintf(
		`{"summary":"admin panel at /admin","source":"http","provenance":"recorded_activity","provenance_activity_id":%d,"confidence":"high"}`, f.act1A))
	f.metGoalA = node(f.expA, "goal", "met", `{"text":"reach the admin panel","vulnclass":"auth"}`)
	f.waivedGoalA = node(f.expA, "goal", "abandoned", `{"text":"dump the database","waived_by_operator":true,"waiver_reason":"out of scope"}`)
	f.findingNodeA = node(f.expA, "finding", "confirmed", `{"summary":"SQL injection in login","vulnclass":"sqli","severity":"high"}`)
	f.findingA = one(`INSERT INTO findings (task_id, node_id, vulnclass, name, severity, summary, evidence, report, status, poe_level, verification_status)
VALUES ($1, $2, 'sqli', 'SQLi', 'high', 'summary', 'evidence', $3, 'confirmed', 2, 'verified') RETURNING id`, f.taskA, f.findingNodeA, f.findingReportSecret)
	edge(f.expA, f.intentA, "yields", f.factA)
	edge(f.expA, f.intentA, "yields", f.findingNodeA)
	edge(f.expA, f.factA, "proves", f.metGoalA)
	if _, err := c.Exec(ctx, `INSERT INTO planner_progress (exploration_id, state, reason, fingerprint, failures) VALUES ($1, 'retrying', $2, 'fp', 2)`, f.expA, f.plannerSecret); err != nil {
		t.Fatal(err)
	}

	f.intentB = node(f.expB, "intent", "done", `{"summary":"task B intent"}`)
	f.factB = node(f.expB, "fact", "confirmed", `{"summary":"task B fact"}`)
	f.actB = activity(f.expB, &f.intentB, "task B activity", "detail B", `{}`)

	node(f.expC, "intent", "open", `{"summary":"deleted task intent"}`)
	activity(f.expC, nil, "deleted task activity", "", `{}`)
	return f
}

func sqlState(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code
	}
	return ""
}

func TestIntegrationReadOnlyRoleAndQueries(t *testing.T) {
	admin := adminDSN(t)
	ctx := context.Background()
	ac := adminConn(t, admin)
	password := randomHex(16)

	oid, err := ApplyReadOnlyRole(ctx, admin, 0, config.NewSecret(password))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// The first drop takes the role with its OID; the second finds none.
		for i, want := range []bool{true, false} {
			if dropped, err := DropReadOnlyRole(context.Background(), admin, oid); err != nil || dropped != want {
				t.Errorf("drop #%d = %v, %v; want %v", i+1, dropped, err, want)
			}
		}
		var role, schema bool
		_ = ac.QueryRow(context.Background(), `SELECT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'artex_brain_ro'),
       EXISTS (SELECT 1 FROM pg_namespace WHERE nspname = 'brain_ro')`).Scan(&role, &schema)
		if role || schema {
			t.Errorf("after drop: role %v, schema %v", role, schema)
		}
	})
	var stored uint32
	if err := ac.QueryRow(ctx, `SELECT oid FROM pg_roles WHERE rolname = 'artex_brain_ro'`).Scan(&stored); err != nil || stored != oid {
		t.Fatalf("ApplyReadOnlyRole returned OID %d; pg_roles has %d (%v)", oid, stored, err)
	}
	if again, err := ApplyReadOnlyRole(ctx, admin, oid, config.NewSecret(password)); err != nil || again != oid { // idempotent
		t.Fatalf("second apply = %d, %v; want OID %d", again, err, oid)
	}
	// A new role where one exists, or another OID, is not the role: nothing
	// is applied (the password stays, as the logins below show) or dropped.
	for _, other := range []uint32{0, oid + 1} {
		if _, err := ApplyReadOnlyRole(ctx, admin, other, config.NewSecret("wrong-"+password)); !errors.Is(err, ErrRoleChanged) {
			t.Errorf("apply to OID %d = %v, want ErrRoleChanged", other, err)
		}
	}
	if dropped, err := DropReadOnlyRole(ctx, admin, oid+1); err != nil || dropped {
		t.Errorf("drop of OID %d = %v, %v; want nothing dropped", oid+1, dropped, err)
	}
	f := insertFixture(t, ac)
	ro := roDSN(t, admin, password)

	if _, err := Open(ctx, admin, Options{Logger: quietLogger()}); err == nil || !strings.Contains(err.Error(), "artex_brain_ro") {
		t.Errorf("Open with the administrator DSN = %v, want a refusal", err)
	}
	if _, err := Open(ctx, roDSN(t, admin, "wrong-"+password), Options{Logger: quietLogger()}); err == nil {
		t.Error("Open with a wrong password succeeded")
	}
	var logs syncBuffer
	db, err := Open(ctx, ro, Options{Logger: slog.New(slog.NewTextHandler(&logs, nil))})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Ping(ctx); err != nil {
		t.Fatalf("ping: %v", err)
	}

	t.Run("resolver", func(t *testing.T) {
		for _, c := range []struct {
			exp, task int64
			ok        bool
		}{{f.expA, f.taskA, true}, {f.expB, f.taskB, true}, {f.expC, 0, false}, {1 << 60, 0, false}} {
			for range 2 { // second answer from the cache
				id, ok, err := db.TaskForExploration(ctx, c.exp)
				if err != nil || ok != c.ok || id != c.task {
					t.Errorf("TaskForExploration(%d) = %d %v %v, want %d %v", c.exp, id, ok, err, c.task, c.ok)
				}
			}
		}
	})

	t.Run("task", func(t *testing.T) {
		task, err := db.Task(ctx, f.taskA)
		if err != nil {
			t.Fatal(err)
		}
		if task.TaskID != f.taskA || task.ExplorationID != f.expA || task.Name != "it-A" || task.Status != "running" ||
			task.ExplorationStatus != "open" || task.Progress.State != "retrying" || task.Progress.Failures != 2 {
			t.Errorf("task A = %+v", task)
		}
		if task, err := db.Task(ctx, f.taskB); err != nil || task.Progress.State != "" {
			t.Errorf("task B = %+v, %v", task, err)
		}
		if _, err := db.Task(ctx, f.taskC); !errors.Is(err, ErrNotFound) {
			t.Errorf("deleted task C: %v", err)
		}
		if p, err := db.Progress(ctx, f.taskA); err != nil || p.State != "retrying" || p.RoundNo != 0 {
			t.Errorf("progress A = %+v, %v", p, err)
		}
		if _, err := db.Progress(ctx, f.taskC); !errors.Is(err, ErrNotFound) {
			t.Errorf("progress C: %v", err)
		}
	})

	t.Run("intents", func(t *testing.T) {
		in, err := db.Intents(ctx, f.taskA, nil, 0, 0)
		if err != nil || len(in) != 1 {
			t.Fatalf("intents A = %+v, %v", in, err)
		}
		if i := in[0]; i.ID != f.intentA || i.State != "running" || i.Summary != "probe the login form" ||
			i.NotBefore != "2026-12-21T10:00:00Z" || i.Owner != "worker-1" || i.Priority != 3 {
			t.Errorf("intent = %+v", i)
		}
		if in, _ := db.Intents(ctx, f.taskA, []string{"done", "open"}, 0, 10); len(in) != 0 {
			t.Errorf("state filter: %+v", in)
		}
		if in, _ := db.Intents(ctx, f.taskB, []string{"done"}, 0, 10); len(in) != 1 || in[0].ID != f.intentB {
			t.Errorf("intents B = %+v", in)
		}
		if in, _ := db.Intents(ctx, f.taskC, nil, 0, 10); len(in) != 0 {
			t.Errorf("intents of the deleted task: %+v", in)
		}
	})

	t.Run("facts goals findings", func(t *testing.T) {
		facts, err := db.Facts(ctx, f.taskA, 0, 0)
		if err != nil || len(facts) != 1 {
			t.Fatalf("facts A = %+v, %v", facts, err)
		}
		if x := facts[0]; x.ID != f.factA || x.ProvenanceActivityID != f.act1A || x.IntentID != f.intentA ||
			x.Source != "http" || x.Provenance != "recorded_activity" || x.ProvenanceKind != "tool" || x.Confidence != "high" {
			t.Errorf("fact = %+v", x)
		}
		goals, err := db.Goals(ctx, f.taskA)
		if err != nil || len(goals) != 2 {
			t.Fatalf("goals A = %+v, %v", goals, err)
		}
		if g := goals[0]; g.ID != f.metGoalA || g.State != "met" || !slices.Equal(g.ProofIDs, []int64{f.factA}) || g.WaivedByOperator {
			t.Errorf("met goal = %+v", g)
		}
		if g := goals[1]; g.ID != f.waivedGoalA || !g.WaivedByOperator || g.WaiverReason != "out of scope" || len(g.ProofIDs) != 0 {
			t.Errorf("waived goal = %+v", g)
		}
		fn, err := db.FindingNodes(ctx, f.taskA, 0, 0)
		if err != nil || len(fn) != 1 {
			t.Fatalf("finding nodes A = %+v, %v", fn, err)
		}
		if x := fn[0]; x.ID != f.findingNodeA || x.FindingID != f.findingA || x.Status != "confirmed" || x.PoELevel != 2 ||
			x.VerificationStatus != "verified" || x.Severity != "high" || x.IntentID != f.intentA {
			t.Errorf("finding node = %+v", x)
		}
		if facts, _ := db.Facts(ctx, f.taskB, 0, 0); len(facts) != 1 || facts[0].ID != f.factB {
			t.Errorf("facts B = %+v", facts)
		}
	})

	t.Run("graph pages", func(t *testing.T) {
		for name, page := range map[string]func(before int64) (int, error){
			"facts":    func(b int64) (int, error) { r, err := db.Facts(ctx, f.taskA, b, 1); return len(r), err },
			"intents":  func(b int64) (int, error) { r, err := db.Intents(ctx, f.taskA, nil, b, 1); return len(r), err },
			"findings": func(b int64) (int, error) { r, err := db.FindingNodes(ctx, f.taskA, b, 1); return len(r), err },
		} {
			id := map[string]int64{"facts": f.factA, "intents": f.intentA, "findings": f.findingNodeA}[name]
			for before, want := range map[int64]int{0: 1, id + 1: 1, id: 0} {
				if n, err := page(before); err != nil || n != want {
					t.Errorf("%s before %d (node %d): %d rows, %v; want %d", name, before, id, n, err, want)
				}
			}
		}
	})

	t.Run("activity nodes edges", func(t *testing.T) {
		acts, err := db.ActivitySince(ctx, f.taskA, 0, 0)
		if err != nil || len(acts) != 2 || acts[0].ID != f.act1A || acts[1].ID != f.act2A {
			t.Fatalf("activity A = %+v, %v", acts, err)
		}
		if a := acts[0]; a.NodeID != f.intentA || a.DetailBytes != len(f.detail1A) || a.Summary != "requested /login" ||
			a.InputTokens == nil || *a.InputTokens != 120 {
			t.Errorf("activity = %+v", a)
		}
		if acts, _ := db.ActivitySince(ctx, f.taskA, f.act1A, 0); len(acts) != 1 || acts[0].ID != f.act2A {
			t.Errorf("activity since %d = %+v", f.act1A, acts)
		}
		if acts, _ := db.ActivitySince(ctx, f.taskB, 0, 1); len(acts) != 1 || acts[0].ID != f.actB {
			t.Errorf("activity B = %+v", acts)
		}
		if acts, err := db.ActivityBefore(ctx, f.taskA, 0, 0); err != nil || len(acts) != 2 || acts[0].ID != f.act2A || acts[1].ID != f.act1A {
			t.Errorf("newest activity A = %+v, %v", acts, err)
		}
		if acts, _ := db.ActivityBefore(ctx, f.taskA, f.act2A, 0); len(acts) != 1 || acts[0].ID != f.act1A || acts[0].DetailBytes != len(f.detail1A) {
			t.Errorf("activity before %d = %+v", f.act2A, acts)
		}
		n, err := db.Node(ctx, f.taskA, f.factA)
		if err != nil || n.Kind != "fact" {
			t.Fatalf("node = %+v, %v", n, err)
		}
		var payload map[string]any
		if err := json.Unmarshal(n.Payload, &payload); err != nil || payload["summary"] != "admin panel at /admin" {
			t.Errorf("payload = %s (%v)", n.Payload, err)
		}
		if _, err := db.Node(ctx, f.taskB, f.factA); !errors.Is(err, ErrNotFound) {
			t.Errorf("node of task A read as task B: %v", err)
		}
		if e, err := db.Edges(ctx, f.taskA, nil, 0); err != nil || len(e) != 3 {
			t.Errorf("edges A = %+v, %v", e, err)
		}
		if e, _ := db.Edges(ctx, f.taskA, []string{"proves"}, 0); len(e) != 1 || e[0].SrcID != f.factA || e[0].DstID != f.metGoalA {
			t.Errorf("proves edges = %+v", e)
		}
		if e, _ := db.Edges(ctx, f.taskB, nil, 0); len(e) != 0 {
			t.Errorf("edges B = %+v", e)
		}
	})

	t.Run("role boundaries", func(t *testing.T) {
		rc, err := pgx.Connect(ctx, ro.Value())
		if err != nil {
			t.Fatal(err)
		}
		defer rc.Close(ctx)
		for q, want := range map[string]string{
			`SELECT count(*) FROM public.tasks`:                      "42501", // insufficient privilege
			`SELECT count(*) FROM public.users`:                      "42501",
			`SELECT count(*) FROM public.llm_profiles`:               "42501",
			`SELECT unclaim_token FROM brain_ro.nodes LIMIT 1`:       "42703", // undefined column
			`SELECT detail FROM brain_ro.activity LIMIT 1`:           "42703",
			`SELECT metadata FROM brain_ro.activity LIMIT 1`:         "42703",
			`SELECT reason FROM brain_ro.planner_progress LIMIT 1`:   "42703",
			`CREATE TEMP TABLE scratch (i int)`:                      "25006", // read-only transaction
			`CREATE VIEW brain_ro.extra AS SELECT 1 AS one`:          "25006",
			`SELECT count(*) FROM public.exploration_nodes`:          "42501",
			`SELECT count(*) FROM public.task_credentials`:           "42501",
			`SELECT count(*) FROM public.traffic_evidence_snapshots`: "42501",
			`SELECT count(*) FROM public.user_sessions`:              "42501",
			`SELECT count(*) FROM public.llm_records`:                "42501",
			`SELECT count(*) FROM public.intercept_pending`:          "42501",
			`SELECT count(*) FROM public.chat_bridge_approvals`:      "42501",
			`SELECT count(*) FROM public.mcp_servers`:                "42501",
			`SELECT count(*) FROM public.notification_channels`:      "42501",
			`SELECT count(*) FROM public.settings`:                   "42501",
			`SELECT count(*) FROM public.findings`:                   "42501",
			`SELECT count(*) FROM public.activity`:                   "42501",
			`SELECT count(*) FROM public.planner_progress`:           "42501",
			`SELECT count(*) FROM public.exploration_edges`:          "42501",
			`SELECT count(*) FROM public.explorations`:               "42501",
			`SELECT count(*) FROM public.user_identities`:            "42501",
			`SELECT count(*) FROM public.chat_bridges`:               "42501",
			`SELECT count(*) FROM public.tools`:                      "42501",
		} {
			_, err := rc.Exec(ctx, q)
			if got := sqlState(err); got != want {
				t.Errorf("%s: SQLSTATE %q (%v), want %s", q, got, err, want)
			}
		}
		for setting, want := range map[string]string{
			"default_transaction_read_only": "on", "statement_timeout": "5s", "search_path": "brain_ro",
			"idle_in_transaction_session_timeout": "30s",
		} {
			var got string
			if err := rc.QueryRow(ctx, "SELECT current_setting($1)", setting).Scan(&got); err != nil || got != want {
				t.Errorf("%s = %q (%v), want %q", setting, got, err, want)
			}
		}
		var cols []string
		rows, _ := rc.Query(ctx, `SELECT table_name || '.' || column_name FROM information_schema.columns
WHERE table_schema = 'brain_ro' ORDER BY table_name, ordinal_position`)
		cols, err = pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		want := []string{
			"activity.task_id", "activity.id", "activity.node_id", "activity.worker", "activity.kind", "activity.tool",
			"activity.tool_use_id", "activity.is_error", "activity.summary", "activity.main_seg", "activity.input_tokens",
			"activity.output_tokens", "activity.cache_read_tokens", "activity.cache_write_tokens", "activity.detail_bytes",
			"activity.created_at",
			"edges.task_id", "edges.src_id", "edges.dst_id", "edges.rel", "edges.created_at",
			"findings.task_id", "findings.id", "findings.node_id", "findings.vulnclass", "findings.name", "findings.severity",
			"findings.status", "findings.report_state", "findings.verification_status", "findings.poe_level",
			"findings.evidence_version", "findings.report_evidence_version", "findings.created_at",
			"nodes.task_id", "nodes.id", "nodes.exploration_id", "nodes.kind", "nodes.payload", "nodes.priority", "nodes.state",
			"nodes.origin", "nodes.owner", "nodes.blocked_reason", "nodes.delete_reason", "nodes.content_version",
			"nodes.cold_since_round", "nodes.created_at", "nodes.updated_at", "nodes.completed_at", "nodes.last_heartbeat_at",
			"planner_progress.task_id", "planner_progress.state", "planner_progress.failures", "planner_progress.next_check_at",
			"planner_progress.updated_at",
			"tasks.task_id", "tasks.exploration_id", "tasks.name", "tasks.description", "tasks.goal", "tasks.status",
			"tasks.paused", "tasks.queued", "tasks.task_mode", "tasks.end_reason", "tasks.turbo", "tasks.target_gate",
			"tasks.coverage_enabled", "tasks.timeout_seconds", "tasks.deadline_at", "tasks.first_run_at", "tasks.completed_at",
			"tasks.archived_at", "tasks.created_at", "tasks.updated_at", "tasks.exploration_status", "tasks.round_no",
		}
		if !slices.Equal(cols, want) {
			t.Errorf("brain_ro columns:\n got %v\nwant %v", cols, want)
		}
		// No view row carries the excluded values.
		var leaked bool
		err = rc.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM brain_ro.nodes n WHERE n.payload::text LIKE '%' || $1 || '%')
    OR EXISTS (SELECT 1 FROM brain_ro.activity a WHERE a.summary LIKE '%' || $2 || '%')
    OR EXISTS (SELECT 1 FROM brain_ro.findings f WHERE f.name LIKE '%' || $3 || '%')`,
			f.unclaimToken, f.activitySecret, f.findingReportSecret).Scan(&leaked)
		if err != nil || leaked {
			t.Errorf("excluded values visible: %v %v", leaked, err)
		}
	})

	t.Run("reconnects after the server drops the connection", func(t *testing.T) {
		if _, err := db.Task(ctx, f.taskA); err != nil {
			t.Fatal(err)
		}
		var n int
		if err := ac.QueryRow(ctx, `SELECT count(pg_terminate_backend(pid)) FROM pg_stat_activity
WHERE usename = 'artex_brain_ro' AND application_name = 'artex-mcp'`).Scan(&n); err != nil || n == 0 {
			t.Fatalf("terminated %d backends: %v", n, err)
		}
		for i := 0; ; i++ { // wait until the backends are gone
			if err := ac.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE usename = 'artex_brain_ro'`).Scan(&n); err != nil {
				t.Fatal(err)
			}
			if n == 0 {
				break
			}
			if i == 200 {
				t.Fatalf("%d read-only backends still running", n)
			}
			time.Sleep(10 * time.Millisecond)
		}
		if _, err := db.Task(ctx, f.taskA); err != nil {
			t.Errorf("query after the connection was dropped: %v", err)
		}
		if !strings.Contains(logs.String(), "database connection lost; retrying") {
			t.Errorf("the retry was not logged: %q", logs.String())
		}
		if strings.Contains(logs.String(), password) {
			t.Error("the log holds the password")
		}
	})
}

type syncBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func TestIntegrationServiceUser(t *testing.T) {
	admin := adminDSN(t)
	ctx := context.Background()
	ac := adminConn(t, admin)
	name := "artex-mcp-it-" + randomHex(4)
	password := randomHex(16)
	t.Cleanup(func() {
		_, _ = ac.Exec(context.Background(), `DELETE FROM users WHERE lower(username) = lower($1)`, name)
	})

	id, err := CreateServiceUser(ctx, admin, "  "+name+"  ", config.NewSecret(password))
	if err != nil {
		t.Fatal(err)
	}
	var hash, source, display string
	var breakGlass bool
	var storedID int64
	err = ac.QueryRow(ctx, `SELECT id, password_hash, source, display_name, is_break_glass FROM users WHERE username = $1`, name).
		Scan(&storedID, &hash, &source, &display, &breakGlass)
	if err != nil {
		t.Fatal(err)
	}
	if storedID != id {
		t.Errorf("CreateServiceUser returned id %d, the row has %d", id, storedID)
	}
	if bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) != nil || source != "local" || breakGlass || display == "" {
		t.Errorf("stored user: source %q, break-glass %v, display %q", source, breakGlass, display)
	}
	if cost, _ := bcrypt.Cost([]byte(hash)); cost != bcrypt.DefaultCost {
		t.Errorf("bcrypt cost %d", cost)
	}
	if _, err := CreateServiceUser(ctx, admin, strings.ToUpper(name), config.NewSecret(password)); !errors.Is(err, ErrUserExists) {
		t.Errorf("duplicate (other case) = %v, want ErrUserExists", err)
	}
	// Another id, or another name, is not the user: nothing is deleted.
	for _, c := range []struct {
		id   int64
		name string
	}{{id + 1, name}, {id, name + "-other"}} {
		if deleted, err := DeleteServiceUser(ctx, admin, c.id, c.name); err != nil || deleted {
			t.Errorf("delete (%d, %s) = %v %v, want nothing deleted", c.id, c.name, deleted, err)
		}
	}
	for i, want := range []bool{true, false} {
		deleted, err := DeleteServiceUser(ctx, admin, id, strings.ToUpper(name))
		if err != nil || deleted != want {
			t.Errorf("delete #%d = %v %v, want %v", i+1, deleted, err, want)
		}
	}
	var breakGlassLeft bool
	if err := ac.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM users WHERE is_break_glass)`).Scan(&breakGlassLeft); err != nil || !breakGlassLeft {
		t.Errorf("break-glass user missing: %v", err)
	}
}
