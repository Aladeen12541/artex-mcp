package mcpserver

import (
	"context"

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
// they return review.ErrNoDB and the engine marks them skipped. The activity
// is paged once (up to activityCap rows) and shared by the checks that read
// it; scan records how much was read.
type reviewData struct {
	api  *artexapi.Client
	db   *artexdb.DB    // optional
	acts activityReader // the activity source: db when set
	scan *activityScan  // filled by the first Activity call
}

func newReviewData(api *artexapi.Client, db *artexdb.DB) *reviewData {
	r := &reviewData{api: api, db: db}
	if db != nil {
		r.acts = db
	}
	return r
}

func (r *reviewData) Goals(ctx context.Context, task int64) ([]artexdb.Goal, error) {
	if r.db == nil {
		return nil, review.ErrNoDB
	}
	return r.db.Goals(ctx, task)
}

func (r *reviewData) Facts(ctx context.Context, task int64) ([]artexdb.Fact, error) {
	if r.db == nil {
		return nil, review.ErrNoDB
	}
	return r.db.Facts(ctx, task, 0)
}

func (r *reviewData) FindingNodes(ctx context.Context, task int64) ([]artexdb.FindingNode, error) {
	if r.db == nil {
		return nil, review.ErrNoDB
	}
	return r.db.FindingNodes(ctx, task, 0)
}

func (r *reviewData) Intents(ctx context.Context, task int64) ([]artexdb.Intent, error) {
	if r.db == nil {
		return nil, review.ErrNoDB
	}
	return r.db.Intents(ctx, task, nil, 0)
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
	page, err := r.api.InterceptItems(ctx, task, artexapi.InterceptQuery{})
	if err != nil {
		return nil, err
	}
	return page.Items, nil
}

func (r *reviewData) APIFindings(ctx context.Context, task int64) ([]artexapi.Finding, error) {
	return r.api.TaskFindings(ctx, task)
}
