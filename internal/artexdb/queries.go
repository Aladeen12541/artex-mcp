package artexdb

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// The queries below read only brain_ro views. Every per-task query filters
// by "task_id = $1" (enforced by a unit test); qResolve maps an exploration
// to its task and qCheck inspects the session itself.
const (
	qCheck = `SELECT to_regclass('brain_ro.tasks') IS NOT NULL,
       (SELECT r.rolsuper OR r.rolbypassrls FROM pg_catalog.pg_roles r WHERE r.rolname = current_user)
       OR EXISTS (SELECT 1
                    FROM pg_catalog.pg_class c
                    JOIN pg_catalog.pg_namespace s ON s.oid = c.relnamespace
                   WHERE s.nspname = 'public' AND c.relname IN ('tasks', 'exploration_nodes', 'users', 'llm_profiles')
                     AND has_any_column_privilege(c.oid, 'SELECT'))`

	qResolve = `SELECT t.task_id FROM brain_ro.tasks t WHERE t.exploration_id = $1`

	qTask = `SELECT t.task_id, t.exploration_id, t.name, t.description, t.goal, t.status, t.paused, t.queued,
       t.task_mode, t.end_reason, t.turbo, t.target_gate, t.coverage_enabled, t.timeout_seconds,
       t.deadline_at, t.first_run_at, t.completed_at, t.archived_at, t.created_at, t.updated_at,
       t.exploration_status, t.round_no,
       p.state, p.failures, p.next_check_at, p.updated_at
  FROM brain_ro.tasks t
  LEFT JOIN brain_ro.planner_progress p ON p.task_id = t.task_id
 WHERE t.task_id = $1`

	qProgress = `SELECT t.round_no, p.state, p.failures, p.next_check_at, p.updated_at
  FROM brain_ro.tasks t
  LEFT JOIN brain_ro.planner_progress p ON p.task_id = t.task_id
 WHERE t.task_id = $1`

	qIntents = `SELECT n.id, n.state, n.priority, COALESCE(n.origin, ''), COALESCE(n.owner, ''),
       COALESCE(n.blocked_reason, ''), COALESCE(n.delete_reason, ''),
       left(COALESCE(n.payload->>'summary', ''), 300), COALESCE(n.payload->>'not_before', ''),
       n.created_at, n.updated_at, n.completed_at, n.last_heartbeat_at
  FROM brain_ro.nodes n
 WHERE n.task_id = $1 AND n.kind = 'intent' AND (cardinality($2::text[]) = 0 OR n.state = ANY($2::text[]))
   AND ($3::bigint = 0 OR n.id < $3::bigint)
 ORDER BY n.id DESC
 LIMIT $4`

	qFacts = `SELECT n.id, n.state, COALESCE(n.origin, ''),
       left(COALESCE(n.payload->>'summary', ''), 300),
       COALESCE(n.payload->>'source', ''), COALESCE(n.payload->>'provenance', ''), p.id,
       COALESCE(n.payload->>'confidence', ''),
       (SELECT min(e.src_id) FROM brain_ro.edges e WHERE e.task_id = n.task_id AND e.dst_id = n.id AND e.rel = 'yields'),
       COALESCE(a.kind, ''), n.created_at
  FROM brain_ro.nodes n
  CROSS JOIN LATERAL (SELECT CASE WHEN jsonb_typeof(n.payload->'provenance_activity_id') = 'number'
             AND (n.payload->>'provenance_activity_id')::numeric BETWEEN 1 AND 9223372036854775806
            THEN (n.payload->>'provenance_activity_id')::numeric::bigint END AS id) p
  LEFT JOIN brain_ro.activity a ON a.task_id = n.task_id AND a.id = p.id
 WHERE n.task_id = $1 AND n.kind = 'fact' AND ($2::bigint = 0 OR n.id < $2::bigint)
 ORDER BY n.id DESC
 LIMIT $3`

	qGoals = `SELECT n.id, n.state, COALESCE(n.origin, ''),
       COALESCE(n.payload->>'text', ''), COALESCE(n.payload->>'vulnclass', ''),
       COALESCE(n.payload->'waived_by_operator' = 'true'::jsonb, false),
       COALESCE(n.payload->>'waiver_reason', ''),
       ARRAY(SELECT e.src_id FROM brain_ro.edges e
              WHERE e.task_id = n.task_id AND e.dst_id = n.id AND e.rel = 'proves' ORDER BY e.src_id),
       n.created_at, n.updated_at, n.completed_at
  FROM brain_ro.nodes n
 WHERE n.task_id = $1 AND n.kind = 'goal'
 ORDER BY n.id`

	qFindingNodes = `SELECT n.id, n.state, left(COALESCE(n.payload->>'summary', ''), 300),
       COALESCE(n.payload->>'vulnclass', ''), COALESCE(n.payload->>'severity', ''),
       f.id, COALESCE(f.status, ''), COALESCE(f.report_state, ''), COALESCE(f.verification_status, ''),
       COALESCE(f.poe_level, 0),
       (SELECT min(e.src_id) FROM brain_ro.edges e WHERE e.task_id = n.task_id AND e.dst_id = n.id AND e.rel = 'yields'),
       n.created_at
  FROM brain_ro.nodes n
  LEFT JOIN LATERAL (SELECT f.id, f.status, f.report_state, f.verification_status, f.poe_level
                       FROM brain_ro.findings f
                      WHERE f.task_id = n.task_id AND f.node_id = n.id
                      ORDER BY f.id DESC LIMIT 1) f ON true
 WHERE n.task_id = $1 AND n.kind = 'finding' AND ($2::bigint = 0 OR n.id < $2::bigint)
 ORDER BY n.id DESC
 LIMIT $3`

	activityCols = `SELECT a.id, COALESCE(a.node_id, 0), COALESCE(a.worker, ''), COALESCE(a.kind, ''),
       COALESCE(a.tool, ''), COALESCE(a.tool_use_id, ''), a.is_error, COALESCE(a.summary, ''), a.main_seg,
       a.input_tokens, a.output_tokens, a.cache_read_tokens, a.cache_write_tokens,
       COALESCE(a.detail_bytes, 0), a.created_at
  FROM brain_ro.activity a
`
	qActivitySince = activityCols + ` WHERE a.task_id = $1 AND a.id > $2
 ORDER BY a.id
 LIMIT $3`

	qActivityBefore = activityCols + ` WHERE a.task_id = $1 AND ($2::bigint = 0 OR a.id < $2::bigint)
 ORDER BY a.id DESC
 LIMIT $3`

	qNode = `SELECT n.id, n.kind, n.state, n.priority, COALESCE(n.origin, ''), COALESCE(n.owner, ''),
       COALESCE(n.blocked_reason, ''), COALESCE(n.delete_reason, ''), n.payload, n.content_version,
       n.created_at, n.updated_at, n.completed_at, n.last_heartbeat_at
  FROM brain_ro.nodes n
 WHERE n.task_id = $1 AND n.id = $2`

	qEdges = `SELECT e.src_id, e.dst_id, e.rel, e.created_at
  FROM brain_ro.edges e
 WHERE e.task_id = $1 AND (cardinality($2::text[]) = 0 OR e.rel = ANY($2::text[]))
 ORDER BY e.src_id, e.dst_id, e.rel
 LIMIT $3`
)

// perTaskQueries lists every query that must filter by the caller's task.
var perTaskQueries = map[string]string{
	"task": qTask, "progress": qProgress, "intents": qIntents, "facts": qFacts, "goals": qGoals,
	"finding nodes": qFindingNodes, "activity": qActivitySince, "activity page": qActivityBefore, "node": qNode, "edges": qEdges,
}

// ErrNotFound is returned when a task or node does not exist (or belongs to
// a deleted task).
var ErrNotFound = errors.New("artexdb: not found")

// List limits.
const (
	defaultLimit = 200
	maxLimit     = 1000
)

func clamp(limit int) int {
	if limit <= 0 {
		return defaultLimit
	}
	return min(limit, maxLimit)
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// Progress is a task's planner state and round. The planner's reason text
// is not in the views (it can hold a provider's error body).
type Progress struct {
	RoundNo int64
	// State is active | waiting | stalled | needs_attention | retrying; ""
	// when the planner has not recorded progress yet.
	State       string
	Failures    int
	NextCheckAt *time.Time
	UpdatedAt   *time.Time
}

// Task is a live task's row.
type Task struct {
	TaskID            int64
	ExplorationID     int64
	Name              string
	Description       string
	Goal              string
	Status            string // created | running | paused | done | failed | timeout
	Paused, Queued    bool
	TaskMode          string
	EndReason         string
	Turbo             bool
	TargetGate        bool
	CoverageEnabled   bool
	TimeoutSeconds    int
	DeadlineAt        *time.Time
	FirstRunAt        *time.Time
	CompletedAt       *time.Time
	ArchivedAt        *time.Time
	CreatedAt         time.Time
	UpdatedAt         time.Time
	ExplorationStatus string // open | achieved | failed
	Progress          Progress
}

// Task returns the task row with its planner progress.
func (d *DB) Task(ctx context.Context, taskID int64) (*Task, error) {
	var t Task
	var state *string
	var failures *int
	err := d.withConn(ctx, "task", func(c *pgx.Conn) error {
		return c.QueryRow(ctx, qTask, taskID).Scan(&t.TaskID, &t.ExplorationID, &t.Name, &t.Description, &t.Goal,
			&t.Status, &t.Paused, &t.Queued, &t.TaskMode, &t.EndReason, &t.Turbo, &t.TargetGate, &t.CoverageEnabled,
			&t.TimeoutSeconds, &t.DeadlineAt, &t.FirstRunAt, &t.CompletedAt, &t.ArchivedAt, &t.CreatedAt, &t.UpdatedAt,
			&t.ExplorationStatus, &t.Progress.RoundNo,
			&state, &failures, &t.Progress.NextCheckAt, &t.Progress.UpdatedAt)
	})
	if err != nil {
		return nil, notFound(err)
	}
	t.Progress.State, t.Progress.Failures = deref(state), derefInt(failures)
	return &t, nil
}

// Progress returns the task's planner progress and round.
func (d *DB) Progress(ctx context.Context, taskID int64) (*Progress, error) {
	var p Progress
	var state *string
	var failures *int
	err := d.withConn(ctx, "progress", func(c *pgx.Conn) error {
		return c.QueryRow(ctx, qProgress, taskID).Scan(&p.RoundNo, &state, &failures, &p.NextCheckAt, &p.UpdatedAt)
	})
	if err != nil {
		return nil, notFound(err)
	}
	p.State, p.Failures = deref(state), derefInt(failures)
	return &p, nil
}

// Intent is an intent node with its payload summary.
type Intent struct {
	ID              int64
	State           string // open | running | paused | done | blocked | exhausted | stopped | deleted
	Priority        int
	Origin, Owner   string
	BlockedReason   string
	DeleteReason    string
	Summary         string // payload summary, at most 300 characters
	NotBefore       string // payload not_before, "" if none
	CreatedAt       time.Time
	UpdatedAt       time.Time
	CompletedAt     *time.Time
	LastHeartbeatAt *time.Time
}

// Intents lists a task's intents, newest first, optionally only in the given
// states; before pages back from an intent id (0 starts at the newest).
func (d *DB) Intents(ctx context.Context, taskID int64, states []string, before int64, limit int) ([]Intent, error) {
	var out []Intent
	err := d.withConn(ctx, "intents", func(c *pgx.Conn) error {
		rows, err := c.Query(ctx, qIntents, taskID, nonNil(states), before, clamp(limit))
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (Intent, error) {
			var i Intent
			err := r.Scan(&i.ID, &i.State, &i.Priority, &i.Origin, &i.Owner, &i.BlockedReason, &i.DeleteReason,
				&i.Summary, &i.NotBefore, &i.CreatedAt, &i.UpdatedAt, &i.CompletedAt, &i.LastHeartbeatAt)
			return i, err
		})
		return err
	})
	return out, err
}

// Fact is a fact node with its declared provenance.
type Fact struct {
	ID                   int64
	State                string // confirmed | dismissed | origin
	Origin               string
	Summary              string // at most 300 characters
	Source               string
	Provenance           string // "recorded_activity" when tied to an activity row
	ProvenanceActivityID int64  // 0 if none
	ProvenanceKind       string // the kind of that activity row (tool_result, tool_use, …); "" if none
	Confidence           string
	IntentID             int64 // the intent that yielded it; 0 if none
	CreatedAt            time.Time
}

// Facts lists a task's facts, newest first; before pages back from a fact id
// (0 starts at the newest).
func (d *DB) Facts(ctx context.Context, taskID, before int64, limit int) ([]Fact, error) {
	var out []Fact
	err := d.withConn(ctx, "facts", func(c *pgx.Conn) error {
		rows, err := c.Query(ctx, qFacts, taskID, before, clamp(limit))
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (Fact, error) {
			var f Fact
			var act, intent *int64
			err := r.Scan(&f.ID, &f.State, &f.Origin, &f.Summary, &f.Source, &f.Provenance, &act, &f.Confidence, &intent, &f.ProvenanceKind, &f.CreatedAt)
			f.ProvenanceActivityID, f.IntentID = derefInt64(act), derefInt64(intent)
			return f, err
		})
		return err
	})
	return out, err
}

// Goal is a goal node with the nodes that prove it.
type Goal struct {
	ID               int64
	State            string // open | met | abandoned
	Origin           string
	Text             string
	VulnClass        string
	WaivedByOperator bool
	WaiverReason     string
	ProofIDs         []int64 // facts and findings linked to the goal by a "proves" edge
	CreatedAt        time.Time
	UpdatedAt        time.Time
	CompletedAt      *time.Time
}

// Goals lists a task's goals in creation order.
func (d *DB) Goals(ctx context.Context, taskID int64) ([]Goal, error) {
	var out []Goal
	err := d.withConn(ctx, "goals", func(c *pgx.Conn) error {
		rows, err := c.Query(ctx, qGoals, taskID)
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (Goal, error) {
			var g Goal
			err := r.Scan(&g.ID, &g.State, &g.Origin, &g.Text, &g.VulnClass, &g.WaivedByOperator, &g.WaiverReason,
				&g.ProofIDs, &g.CreatedAt, &g.UpdatedAt, &g.CompletedAt)
			return g, err
		})
		return err
	})
	return out, err
}

// FindingNode is a finding node with the triage state of its findings row.
type FindingNode struct {
	ID                 int64 // node id
	State              string
	Summary            string // at most 300 characters
	VulnClass          string
	Severity           string
	FindingID          int64 // findings-table id (the API handle); 0 if none
	Status             string
	ReportState        string
	VerificationStatus string
	PoELevel           int
	IntentID           int64 // the intent that yielded it; 0 if none
	CreatedAt          time.Time
}

// FindingNodes lists a task's finding nodes, newest first; before pages back
// from a node id (0 starts at the newest).
func (d *DB) FindingNodes(ctx context.Context, taskID, before int64, limit int) ([]FindingNode, error) {
	var out []FindingNode
	err := d.withConn(ctx, "finding nodes", func(c *pgx.Conn) error {
		rows, err := c.Query(ctx, qFindingNodes, taskID, before, clamp(limit))
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (FindingNode, error) {
			var f FindingNode
			var fid, intent *int64
			err := r.Scan(&f.ID, &f.State, &f.Summary, &f.VulnClass, &f.Severity, &fid, &f.Status, &f.ReportState,
				&f.VerificationStatus, &f.PoELevel, &intent, &f.CreatedAt)
			f.FindingID, f.IntentID = derefInt64(fid), derefInt64(intent)
			return f, err
		})
		return err
	})
	return out, err
}

// Activity is one activity row's metadata (no detail, no metadata column).
type Activity struct {
	ID               int64
	NodeID           int64 // intent id; 0 for planner, main agent and system rows
	Worker           string
	Kind             string
	Tool             string
	ToolUseID        string
	IsError          bool
	Summary          string // at most 500 characters
	MainSeg          *int
	InputTokens      *int
	OutputTokens     *int
	CacheReadTokens  *int
	CacheWriteTokens *int
	DetailBytes      int // size of the detail, readable through the API
	CreatedAt        time.Time
}

// ActivitySince returns a task's activity rows with id > afterID, oldest first.
func (d *DB) ActivitySince(ctx context.Context, taskID, afterID int64, limit int) ([]Activity, error) {
	return d.activity(ctx, qActivitySince, taskID, afterID, limit)
}

// ActivityBefore returns a task's activity rows, newest first; before pages
// back from an activity id (0 starts at the newest).
func (d *DB) ActivityBefore(ctx context.Context, taskID, before int64, limit int) ([]Activity, error) {
	return d.activity(ctx, qActivityBefore, taskID, before, limit)
}

func (d *DB) activity(ctx context.Context, query string, taskID, id int64, limit int) ([]Activity, error) {
	var out []Activity
	err := d.withConn(ctx, "activity", func(c *pgx.Conn) error {
		rows, err := c.Query(ctx, query, taskID, id, clamp(limit))
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (Activity, error) {
			var a Activity
			err := r.Scan(&a.ID, &a.NodeID, &a.Worker, &a.Kind, &a.Tool, &a.ToolUseID, &a.IsError, &a.Summary, &a.MainSeg,
				&a.InputTokens, &a.OutputTokens, &a.CacheReadTokens, &a.CacheWriteTokens, &a.DetailBytes, &a.CreatedAt)
			return a, err
		})
		return err
	})
	return out, err
}

// Node is one graph node with its full payload (task data).
type Node struct {
	ID              int64
	Kind            string
	State           string
	Priority        int
	Origin, Owner   string
	BlockedReason   string
	DeleteReason    string
	Payload         json.RawMessage
	ContentVersion  int
	CreatedAt       time.Time
	UpdatedAt       time.Time
	CompletedAt     *time.Time
	LastHeartbeatAt *time.Time
}

// Node returns one node of the task.
func (d *DB) Node(ctx context.Context, taskID, nodeID int64) (*Node, error) {
	var n Node
	var payload []byte
	err := d.withConn(ctx, "node", func(c *pgx.Conn) error {
		return c.QueryRow(ctx, qNode, taskID, nodeID).Scan(&n.ID, &n.Kind, &n.State, &n.Priority, &n.Origin, &n.Owner,
			&n.BlockedReason, &n.DeleteReason, &payload, &n.ContentVersion, &n.CreatedAt, &n.UpdatedAt, &n.CompletedAt, &n.LastHeartbeatAt)
	})
	if err != nil {
		return nil, notFound(err)
	}
	n.Payload = json.RawMessage(payload)
	return &n, nil
}

// Edge is a graph edge: spawns, derived_from, yields (intent → fact or
// finding), proves (fact or finding → goal) or covers.
type Edge struct {
	SrcID, DstID int64
	Rel          string
	CreatedAt    time.Time
}

// Edges lists a task's edges, optionally only the given relations.
func (d *DB) Edges(ctx context.Context, taskID int64, rels []string, limit int) ([]Edge, error) {
	var out []Edge
	err := d.withConn(ctx, "edges", func(c *pgx.Conn) error {
		rows, err := c.Query(ctx, qEdges, taskID, nonNil(rels), clamp(limit))
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (Edge, error) {
			var e Edge
			err := r.Scan(&e.SrcID, &e.DstID, &e.Rel, &e.CreatedAt)
			return e, err
		})
		return err
	})
	return out, err
}

func notFound(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func derefInt(v *int) int {
	if v == nil {
		return 0
	}
	return *v
}

func derefInt64(v *int64) int64 {
	if v == nil {
		return 0
	}
	return *v
}
