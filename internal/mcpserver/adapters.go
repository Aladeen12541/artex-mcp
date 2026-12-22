package mcpserver

import (
	"context"
	"fmt"

	"artex-mcp/internal/artexapi"
	"artex-mcp/internal/artexdb"
	"artex-mcp/internal/events"
	"artex-mcp/internal/review"
)

// eventsSource adapts the ARTEX API to events.Source (plan §6.11). The API is
// always present; the read-only database, when configured, is used elsewhere.
type eventsSource struct{ api *artexapi.Client }

func (e eventsSource) Name() string { return "ARTEX API" }

func (e eventsSource) Snapshot(ctx context.Context, taskID int64) (int64, events.TaskState, []events.IntentState, error) {
	var tip int64
	if hist, err := e.api.ActivityHistory(ctx, taskID, artexapi.HistoryQuery{Limit: 1}); err == nil {
		tip = hist.SnapshotCursor
	} else {
		return 0, events.TaskState{}, nil, err
	}
	t, err := e.api.GetTask(ctx, taskID)
	if err != nil {
		return 0, events.TaskState{}, nil, err
	}
	ts := events.TaskState{
		Status:     t.Status,
		Paused:     t.Paused,
		Queued:     t.Queued,
		GoalsMet:   t.GoalsMet,
		GoalsTotal: t.GoalsTotal,
		Findings:   t.Findings.Critical + t.Findings.High + t.Findings.Medium + t.Findings.Low,
		InFlight:   t.InFlight,
	}
	// ARTEX lists at most 200 nodes a page, newest first: the states are a
	// sample of the newest intents when the task has more (Intents says so).
	page, err := e.api.Nodes(ctx, taskID, artexapi.NodeQuery{Kinds: []string{"intent"}, Size: 200})
	if err != nil {
		return 0, events.TaskState{}, nil, err
	}
	ts.Intents = page.Total
	intents := make([]events.IntentState, 0, len(page.Items))
	for _, n := range page.Items {
		intents = append(intents, events.IntentState{ID: int64(n.ID), State: n.State})
	}
	return tip, ts, intents, nil
}

func (e eventsSource) Since(ctx context.Context, taskID, after int64, limit int) ([]events.Activity, bool, error) {
	page, err := e.api.Activity(ctx, taskID, after, limit, 0)
	if err != nil {
		return nil, false, err
	}
	out := make([]events.Activity, 0, len(page.Items))
	for _, a := range page.Items {
		ts, _ := artexTime(a.TS)
		out = append(out, events.Activity{
			ID:        a.Seq,
			IntentID:  int64(a.IntentID),
			Worker:    a.Worker,
			Kind:      a.Kind,
			Tool:      a.Tool,
			IsError:   a.IsError,
			Summary:   a.Summary,
			CreatedAt: ts,
		})
	}
	return out, len(out) == limit && limit > 0, nil
}

// reviewData adapts the read-only database and the API to review.Data
// (plan §6.8, decision 8). The graph checks need the database; when it is nil
// they return review.ErrNoDB and the engine marks them skipped. The graph lists
// are read whole, up to graphCap nodes; the activity is paged once (up to
// activityCap rows) and shared by the checks that read it.
type reviewData struct {
	api   *artexapi.Client
	graph graphReader       // the graph source: the database when configured
	acts  activityReader    // the activity source, likewise
	scan  *activityScan     // filled by the first Activity call
	notes map[string]string // by check id: what the check's list leaves out
}

func newReviewData(api *artexapi.Client, db *artexdb.DB) *reviewData {
	r := &reviewData{api: api}
	if db != nil {
		r.graph, r.acts = db, db
	}
	return r
}

// note records what a check's list leaves out; an empty note records nothing.
func (r *reviewData) note(check, note string) {
	if note == "" {
		return
	}
	if r.notes == nil {
		r.notes = map[string]string{}
	}
	r.notes[check] = note
}

func (r *reviewData) Goals(ctx context.Context, task int64) ([]artexdb.Goal, error) {
	if r.graph == nil {
		return nil, review.ErrNoDB
	}
	return r.graph.Goals(ctx, task)
}

func (r *reviewData) Facts(ctx context.Context, task int64) ([]artexdb.Fact, error) {
	if r.graph == nil {
		return nil, review.ErrNoDB
	}
	facts, note, err := scanNodes("facts", func(f artexdb.Fact) int64 { return f.ID }, func(before int64, limit int) ([]artexdb.Fact, error) {
		return r.graph.Facts(ctx, task, before, limit)
	})
	r.note("facts_unbacked", note)
	return facts, err
}

func (r *reviewData) FindingNodes(ctx context.Context, task int64) ([]artexdb.FindingNode, error) {
	if r.graph == nil {
		return nil, review.ErrNoDB
	}
	nodes, _, err := scanNodes("finding nodes", func(n artexdb.FindingNode) int64 { return n.ID }, func(before int64, limit int) ([]artexdb.FindingNode, error) {
		return r.graph.FindingNodes(ctx, task, before, limit)
	})
	return nodes, err
}

func (r *reviewData) Intents(ctx context.Context, task int64) ([]artexdb.Intent, error) {
	if r.graph == nil {
		return nil, review.ErrNoDB
	}
	intents, note, err := scanNodes("intents", func(i artexdb.Intent) int64 { return i.ID }, func(before int64, limit int) ([]artexdb.Intent, error) {
		return r.graph.Intents(ctx, task, nil, before, limit)
	})
	r.note("intents_unfinished", note)
	return intents, err
}

func (r *reviewData) Activity(ctx context.Context, task int64) ([]artexdb.Activity, error) {
	if r.acts == nil {
		return nil, review.ErrNoDB
	}
	if r.scan == nil {
		// The checks read ids, kinds, tools, errors and tokens: drop the
		// summaries to keep up to activityCap rows small.
		sc, err := scanActivity(ctx, r.acts, task, func(a *artexdb.Activity) bool {
			a.Summary = ""
			return true
		})
		if err != nil {
			return nil, err
		}
		r.scan = &sc
	}
	return r.scan.rows, nil
}

func (r *reviewData) Approvals(ctx context.Context, task int64) ([]artexapi.InterceptItem, error) {
	items, total, err := pendingApprovals(ctx, r.api, task, approvalCap)
	if total > len(items) {
		r.note("approvals_pending", fmt.Sprintf("partial: the newest %d of %d pending approvals", len(items), total))
	}
	return items, err
}

func (r *reviewData) APIFindings(ctx context.Context, task int64) ([]artexapi.Finding, error) {
	fs, err := r.api.TaskFindings(ctx, task)
	r.note("findings_unverified", findingsNote(fs))
	return fs, err
}

// findingsNote says when ARTEX's list of a task's findings may leave some out:
// it holds the newest findingsListed of the task's own, and says no more.
func findingsNote(fs []artexapi.Finding) string {
	own := 0
	for _, f := range fs {
		if !f.Inherited {
			own++
		}
	}
	if own < findingsListed {
		return ""
	}
	return fmt.Sprintf("ARTEX lists a task's newest %d findings; older ones, if any, were not checked", findingsListed)
}

// findingsListed is how many of a task's findings GET /api/exploration/findings
// returns.
const findingsListed = 200

// Approval requests, which ARTEX pages: 100 rows at most.
const (
	approvalPage = 100
	approvalCap  = 1000 // the most one tool call reads
)

// pendingApprovals lists a task's pending approval requests, newest first, up to
// limit (rounded up to a page), and how many there are.
func pendingApprovals(ctx context.Context, api *artexapi.Client, task int64, limit int) ([]artexapi.InterceptItem, int, error) {
	var items []artexapi.InterceptItem
	seen := map[artexapi.ID]bool{}
	for page := 1; ; page++ {
		p, err := api.InterceptItems(ctx, task, artexapi.InterceptQuery{Status: "pending", Page: page, Size: approvalPage})
		if err != nil {
			return nil, 0, err
		}
		for _, it := range p.Items {
			// A request made between two reads moves the rows by one.
			if !seen[it.ID] {
				seen[it.ID] = true
				items = append(items, it)
			}
		}
		if total := max(p.Total, len(items)); len(p.Items) == 0 || len(items) >= min(total, limit) {
			return items, total, nil
		}
	}
}
