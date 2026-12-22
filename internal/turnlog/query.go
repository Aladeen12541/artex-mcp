package turnlog

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"artex-mcp/internal/core"
)

// maxList caps list queries.
const maxList = 500

func clampLimit(limit int) int {
	if limit <= 0 || limit > maxList {
		return maxList
	}
	return limit
}

// RecentTurns returns a task's most recent turns, newest first.
func (s *Store) RecentTurns(ctx context.Context, taskID int64, limit int) ([]core.TurnRecord, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT task_id, session_id, seq, principal_id, route_kind, started_at, ended_at,
		outcome_code, prompt_tokens, completion_tokens, usage_estimated
		FROM turns WHERE task_id = ? ORDER BY ended_at DESC, id DESC LIMIT ?`, taskID, clampLimit(limit))
	if err != nil {
		return nil, fmt.Errorf("turnlog: recent turns: %w", err)
	}
	defer rows.Close()
	var out []core.TurnRecord
	for rows.Next() {
		var r core.TurnRecord
		var started, ended int64
		if err := rows.Scan(&r.TaskID, &r.SessionID, &r.Seq, &r.PrincipalID, &r.RouteKind, &started, &ended,
			&r.Outcome, &r.PromptTokens, &r.CompletionTokens, &r.UsageEstimated); err != nil {
			return nil, fmt.Errorf("turnlog: recent turns: %w", err)
		}
		r.StartedAt, r.EndedAt = fromMS(started), fromMS(ended)
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("turnlog: recent turns: %w", err)
	}
	return out, nil
}

// RecentActions returns a task's most recent actions, newest first.
func (s *Store) RecentActions(ctx context.Context, taskID int64, limit int) ([]core.ActionRecord, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT ts, principal_id, operation_code, task_id, decision_code, outcome_code
		FROM actions WHERE task_id = ? ORDER BY ts DESC, id DESC LIMIT ?`, taskID, clampLimit(limit))
	if err != nil {
		return nil, fmt.Errorf("turnlog: recent actions: %w", err)
	}
	defer rows.Close()
	var out []core.ActionRecord
	for rows.Next() {
		var a core.ActionRecord
		var ts int64
		if err := rows.Scan(&ts, &a.PrincipalID, &a.Operation, &a.TaskID, &a.Decision, &a.Outcome); err != nil {
			return nil, fmt.Errorf("turnlog: recent actions: %w", err)
		}
		a.TS = fromMS(ts)
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("turnlog: recent actions: %w", err)
	}
	return out, nil
}

// TaskStats summarises a task's retained turns and actions.
type TaskStats struct {
	TaskID           int64
	Turns            int
	ByRoute          map[string]int // route kind → turns
	ByOutcome        map[string]int // outcome code → turns
	PromptTokens     int64
	CompletionTokens int64
	EstimatedTurns   int // turns whose usage was estimated
	FirstTurn        time.Time
	LastTurn         time.Time
	Actions          int
	DeniedActions    int
	// PartialBefore is set when retention removed some of the task's
	// records: history up to this time is incomplete. Zero means complete.
	PartialBefore time.Time
}

// TaskStats returns the counts for one task.
func (s *Store) TaskStats(ctx context.Context, taskID int64) (TaskStats, error) {
	st := TaskStats{TaskID: taskID, ByRoute: map[string]int{}, ByOutcome: map[string]int{}}
	rows, err := s.db.QueryContext(ctx, `SELECT route_kind, outcome_code, COUNT(*), SUM(prompt_tokens), SUM(completion_tokens),
		SUM(usage_estimated), MIN(started_at), MAX(ended_at) FROM turns WHERE task_id = ? GROUP BY route_kind, outcome_code`, taskID)
	if err != nil {
		return st, fmt.Errorf("turnlog: task stats: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var kind, outcome string
		var n, est int
		var pt, ct, first, last int64
		if err := rows.Scan(&kind, &outcome, &n, &pt, &ct, &est, &first, &last); err != nil {
			return st, fmt.Errorf("turnlog: task stats: %w", err)
		}
		st.Turns += n
		st.ByRoute[kind] += n
		st.ByOutcome[outcome] += n
		st.PromptTokens += pt
		st.CompletionTokens += ct
		st.EstimatedTurns += est
		if f := fromMS(first); st.FirstTurn.IsZero() || f.Before(st.FirstTurn) {
			st.FirstTurn = f
		}
		if l := fromMS(last); l.After(st.LastTurn) {
			st.LastTurn = l
		}
	}
	if err := rows.Err(); err != nil {
		return st, fmt.Errorf("turnlog: task stats: %w", err)
	}
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(decision_code = 'deny'), 0) FROM actions WHERE task_id = ?`, taskID).
		Scan(&st.Actions, &st.DeniedActions); err != nil {
		return st, fmt.Errorf("turnlog: task stats: %w", err)
	}
	var through sql.NullInt64
	if err := s.db.QueryRowContext(ctx, `SELECT MAX(through) FROM pruned WHERE task_id = ?`, taskID).Scan(&through); err != nil {
		return st, fmt.Errorf("turnlog: task stats: %w", err)
	}
	if through.Valid {
		st.PartialBefore = fromMS(through.Int64)
	}
	return st, nil
}

// Summary describes the store as a whole, for the status page.
type Summary struct {
	Retention       time.Duration
	Oldest, Newest  time.Time // time range of the retained turns and actions; zero when empty
	Turns, Actions  int
	Routes, Grants  int
	RunsInterrupted int       // retained runs that ended without a clean shutdown
	LastInterrupted time.Time // when the most recent of them was last seen alive
	LastCleanup     time.Time // zero before the first successful cleanup of this process
	CleanupErr      error     // the last cleanup's failure; nil once one succeeds
}

// Summary returns totals, the retained time range and recovery markers.
func (s *Store) Summary(ctx context.Context) (Summary, error) {
	sum := Summary{Retention: s.retention}
	var oldT, newT, oldA, newA, lastInt sql.NullInt64
	q := `SELECT
		(SELECT COUNT(*) FROM turns), (SELECT MIN(ended_at) FROM turns), (SELECT MAX(ended_at) FROM turns),
		(SELECT COUNT(*) FROM actions), (SELECT MIN(ts) FROM actions), (SELECT MAX(ts) FROM actions),
		(SELECT COUNT(*) FROM routes), (SELECT COUNT(*) FROM grants),
		(SELECT COUNT(*) FROM runs WHERE interrupted = 1), (SELECT MAX(last_seen) FROM runs WHERE interrupted = 1)`
	if err := s.db.QueryRowContext(ctx, q).Scan(&sum.Turns, &oldT, &newT, &sum.Actions, &oldA, &newA,
		&sum.Routes, &sum.Grants, &sum.RunsInterrupted, &lastInt); err != nil {
		return sum, fmt.Errorf("turnlog: summary: %w", err)
	}
	for _, v := range []sql.NullInt64{oldT, oldA} {
		if v.Valid && (sum.Oldest.IsZero() || fromMS(v.Int64).Before(sum.Oldest)) {
			sum.Oldest = fromMS(v.Int64)
		}
	}
	for _, v := range []sql.NullInt64{newT, newA} {
		if v.Valid && fromMS(v.Int64).After(sum.Newest) {
			sum.Newest = fromMS(v.Int64)
		}
	}
	if lastInt.Valid {
		sum.LastInterrupted = fromMS(lastInt.Int64)
	}
	s.mu.Lock()
	sum.LastCleanup, sum.CleanupErr = s.lastClean, s.cleanErr
	s.mu.Unlock()
	return sum, nil
}
