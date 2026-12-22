// Package review computes artex_review: the doctrine §19.2 checklist over the
// data ARTEX recorded for a task (implementation plan §6.8, decision 8). Each
// check is a pass, warn, fail or skip with the node or item ids that back it,
// so an agent can drill down with artex_node, artex_activity or artex_findings.
//
// The graph-based checks (facts, goals, intents, finding nodes, activity) read
// the read-only database; when it is not configured they are reported as
// skipped rather than failing. Pending approvals and finding verification come
// from the ARTEX API and are always available.
package review

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"artex-mcp/internal/artexapi"
	"artex-mcp/internal/artexdb"
)

// ErrNoDB is returned by a Data method whose source is the read-only database
// when that database is not configured. The affected check is marked skipped.
var ErrNoDB = errors.New("review: read-only database not configured")

// Data supplies the records a review reads. The adapter in internal/mcpserver
// implements it over the read-only database and the ARTEX API; tests implement
// it with fixtures.
type Data interface {
	Goals(ctx context.Context, taskID int64) ([]artexdb.Goal, error)
	Facts(ctx context.Context, taskID int64) ([]artexdb.Fact, error)
	FindingNodes(ctx context.Context, taskID int64) ([]artexdb.FindingNode, error)
	Intents(ctx context.Context, taskID int64) ([]artexdb.Intent, error)
	Activity(ctx context.Context, taskID int64) ([]artexdb.Activity, error)
	Approvals(ctx context.Context, taskID int64) ([]artexapi.InterceptItem, error)
	APIFindings(ctx context.Context, taskID int64) ([]artexapi.Finding, error)
}

// Status is a check outcome.
const (
	Pass = "pass" // nothing to flag
	Warn = "warn" // worth a look
	Fail = "fail" // a correctness problem for the run
	Skip = "skip" // the source was unavailable
)

// Check is one review item.
type Check struct {
	ID      string  // stable key, e.g. "goals_unproven"
	Title   string  // human-readable
	Status  string  // Pass | Warn | Fail | Skip
	Summary string  // one line; never carries raw task free text
	IDs     []int64 // node or item ids to drill down with
}

// Report is the whole review.
type Report struct {
	TaskID int64
	Checks []Check
}

// Counts totals the report's checks by status.
func (r Report) Counts() (pass, warn, fail, skip int) {
	for _, c := range r.Checks {
		switch c.Status {
		case Pass:
			pass++
		case Warn:
			warn++
		case Fail:
			fail++
		case Skip:
			skip++
		}
	}
	return
}

// Engine computes reports. It holds no state.
type Engine struct{}

// New returns an Engine.
func New() *Engine { return &Engine{} }

// Compute runs every check for taskID.
func (e *Engine) Compute(ctx context.Context, d Data, taskID int64) (Report, error) {
	r := Report{TaskID: taskID}
	r.Checks = append(r.Checks,
		checkFacts(ctx, d, taskID),
		checkGoals(ctx, d, taskID),
		checkIntents(ctx, d, taskID),
		checkFindings(ctx, d, taskID),
		checkErrors(ctx, d, taskID),
		checkApprovals(ctx, d, taskID),
		checkTokens(ctx, d, taskID),
	)
	return r, nil
}

func skipOrFail(err error, id, title string) (Check, bool) {
	if err == nil {
		return Check{}, false
	}
	if errors.Is(err, ErrNoDB) {
		return Check{ID: id, Title: title, Status: Skip, Summary: "read-only database not configured; this check is unavailable"}, true
	}
	return Check{ID: id, Title: title, Status: Skip, Summary: "source unavailable for this check"}, true
}

// agentKinds are the activity rows that hold what an agent wrote, not what a
// tool returned.
var agentKinds = []string{"tool_use", "text", "thinking", "result"}

// checkFacts: facts not tied to a recorded tool result for their intent. ARTEX
// sets the provenance itself, after matching the evidence: recorded_activity for
// a tool result (or a refusal) it recorded, operator_input for a message the
// operator sent. The facts ARTEX writes itself (origin system: the task's root
// and its fingerprint of the target) are no agent's claim. For a target_response
// fact ARTEX also accepts the record_fact call that carries the evidence, so the
// kind of the cited row decides: the agent's own words back nothing.
func checkFacts(ctx context.Context, d Data, taskID int64) Check {
	const id, title = "facts_unbacked", "Facts backed by recorded tool output"
	facts, err := d.Facts(ctx, taskID)
	if c, bad := skipOrFail(err, id, title); bad {
		return c
	}
	var ids []int64
	var recorded, operator, selfCited int
	for _, f := range facts {
		if f.State == "dismissed" || f.State == "origin" || f.Origin == "system" {
			continue
		}
		switch {
		case f.Provenance == "recorded_activity" && slices.Contains(agentKinds, f.ProvenanceKind):
			selfCited++
			ids = append(ids, f.ID)
		case f.Provenance == "recorded_activity":
			recorded++
		case f.Provenance == "operator_input":
			operator++
		default:
			ids = append(ids, f.ID)
		}
	}
	if len(ids) == 0 {
		summary := fmt.Sprintf("all %d fact(s) cite a recorded tool result", recorded)
		switch {
		case recorded+operator == 0:
			summary = "no facts recorded"
		case operator > 0:
			summary = fmt.Sprintf("all %d fact(s) are backed: %d by recorded tool output, %d by an operator's message", recorded+operator, recorded, operator)
		}
		return Check{ID: id, Title: title, Status: Pass, Summary: summary}
	}
	summary := fmt.Sprintf("%d fact(s) are not backed by a recorded tool result", len(ids))
	if selfCited > 0 {
		summary += fmt.Sprintf("; %d of them cite(s) only the agent's own words (its record_fact call)", selfCited)
	}
	return Check{ID: id, Title: title, Status: Warn, IDs: ids, Summary: summary}
}

// checkGoals: goals met without a proving fact or finding, and operator waivers.
func checkGoals(ctx context.Context, d Data, taskID int64) Check {
	const id, title = "goals_unproven", "Met goals have proof; waivers flagged"
	goals, err := d.Goals(ctx, taskID)
	if c, bad := skipOrFail(err, id, title); bad {
		return c
	}
	var unproven, waived []int64
	for _, g := range goals {
		switch g.State {
		case "met":
			if len(g.ProofIDs) == 0 {
				unproven = append(unproven, g.ID)
			}
		case "abandoned":
			waived = append(waived, g.ID)
		}
		if g.WaivedByOperator && g.State != "abandoned" {
			waived = append(waived, g.ID)
		}
	}
	switch {
	case len(unproven) > 0:
		return Check{ID: id, Title: title, Status: Fail, IDs: unproven,
			Summary: fmt.Sprintf("%d goal(s) are marked met with no proving fact or finding", len(unproven))}
	case len(waived) > 0:
		return Check{ID: id, Title: title, Status: Warn, IDs: waived,
			Summary: fmt.Sprintf("%d goal(s) were waived/abandoned (settled without proof)", len(waived))}
	default:
		return Check{ID: id, Title: title, Status: Pass, Summary: fmt.Sprintf("every met goal among %d has a proof", len(goals))}
	}
}

// checkIntents: intents ended blocked/exhausted/stopped, with reasons available.
func checkIntents(ctx context.Context, d Data, taskID int64) Check {
	const id, title = "intents_unfinished", "Intents ended blocked or exhausted"
	intents, err := d.Intents(ctx, taskID)
	if c, bad := skipOrFail(err, id, title); bad {
		return c
	}
	var ids []int64
	for _, in := range intents {
		switch in.State {
		case "blocked", "exhausted", "stopped":
			ids = append(ids, in.ID)
		}
	}
	if len(ids) == 0 {
		return Check{ID: id, Title: title, Status: Pass, Summary: fmt.Sprintf("none of %d intent(s) ended blocked or exhausted", len(intents))}
	}
	return Check{ID: id, Title: title, Status: Warn, IDs: ids,
		Summary: fmt.Sprintf("%d intent(s) ended blocked/exhausted/stopped; see their reasons", len(ids))}
}

// checkFindings: findings without server-verified bound traffic. Inherited
// findings belong to another task, and one settled as a false positive or a
// duplicate claims nothing.
func checkFindings(ctx context.Context, d Data, taskID int64) Check {
	const id, title = "findings_unverified", "Findings have verified bound traffic"
	fs, err := d.APIFindings(ctx, taskID)
	if c, bad := skipOrFail(err, id, title); bad {
		return c
	}
	var ids []int64
	checked := 0
	for _, f := range fs {
		if f.Inherited || f.Status == "false_positive" || f.Status == "duplicate" || f.VerificationStatus == "false_positive" {
			continue
		}
		checked++
		verified := f.VerificationStatus == "verified" || f.VerificationStatus == "confirmed"
		if !verified || f.TrafficCount == 0 {
			ids = append(ids, int64(f.ID))
		}
	}
	if checked == 0 {
		return Check{ID: id, Title: title, Status: Pass, Summary: "no findings to verify"}
	}
	if len(ids) == 0 {
		return Check{ID: id, Title: title, Status: Pass, Summary: fmt.Sprintf("all %d finding(s) are verified with bound traffic", checked)}
	}
	return Check{ID: id, Title: title, Status: Warn, IDs: ids,
		Summary: fmt.Sprintf("%d finding(s) lack server-verified bound traffic", len(ids))}
}

// errorThreshold flags a worker/role whose error rate is at or above it.
const errorThreshold = 0.34

// checkErrors: error-heavy sessions (per worker/role). ARTEX records each call as
// a tool_use row and a tool_result row; only the result can carry an error.
func checkErrors(ctx context.Context, d Data, taskID int64) Check {
	const id, title = "errors_heavy", "No error-heavy sessions"
	acts, err := d.Activity(ctx, taskID)
	if c, bad := skipOrFail(err, id, title); bad {
		return c
	}
	type agg struct{ errs, tool int }
	by := map[int64]*agg{} // intent id (0 = planner/main) → counts
	for _, a := range acts {
		if a.Kind != "tool_result" {
			continue
		}
		g := by[a.NodeID]
		if g == nil {
			g = &agg{}
			by[a.NodeID] = g
		}
		g.tool++
		if a.IsError {
			g.errs++
		}
	}
	var ids []int64
	for node, g := range by {
		if g.tool >= 5 && float64(g.errs)/float64(g.tool) >= errorThreshold {
			ids = append(ids, node)
		}
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	if len(ids) == 0 {
		return Check{ID: id, Title: title, Status: Pass, Summary: "no session is error-heavy"}
	}
	return Check{ID: id, Title: title, Status: Warn, IDs: ids,
		Summary: fmt.Sprintf("%d session(s) have a high tool-error rate (intent id 0 = planner/main)", len(ids))}
}

// checkApprovals: pending approval requests.
func checkApprovals(ctx context.Context, d Data, taskID int64) Check {
	const id, title = "approvals_pending", "No approvals awaiting a human"
	items, err := d.Approvals(ctx, taskID)
	if c, bad := skipOrFail(err, id, title); bad {
		return c
	}
	var ids []int64
	for _, it := range items {
		if it.Status == "pending" {
			ids = append(ids, int64(it.ID))
		}
	}
	if len(ids) == 0 {
		return Check{ID: id, Title: title, Status: Pass, Summary: "no approvals are pending"}
	}
	return Check{ID: id, Title: title, Status: Warn, IDs: ids,
		Summary: fmt.Sprintf("%d approval(s) await a human decision (ARTEX approvals stay human-only)", len(ids))}
}

// checkTokens: informational token usage per worker/role. ARTEX's usage rows
// carry a run's count so far and its result row the run's total, so a run counts
// once: by its result, or by its last usage row while it has none.
func checkTokens(ctx context.Context, d Data, taskID int64) Check {
	const id, title = "tokens_by_role", "Token usage by role"
	acts, err := d.Activity(ctx, taskID)
	if c, bad := skipOrFail(err, id, title); bad {
		return c
	}
	type tok struct{ in, out int }
	type run struct {
		node   int64
		worker string
		seg    int
	}
	by := map[string]*tok{}
	open := map[run]tok{} // runs with usage rows and no result yet
	add := func(worker string, n tok) {
		if worker == "" {
			worker = "main/planner"
		}
		if by[worker] == nil {
			by[worker] = &tok{}
		}
		by[worker].in += n.in
		by[worker].out += n.out
	}
	for _, a := range acts {
		if a.Kind != "usage" && a.Kind != "result" {
			continue
		}
		key := run{node: a.NodeID, worker: a.Worker}
		if a.MainSeg != nil {
			key.seg = *a.MainSeg
		}
		n, counted := open[key]
		if a.InputTokens != nil {
			n.in, counted = *a.InputTokens, true
		}
		if a.OutputTokens != nil {
			n.out, counted = *a.OutputTokens, true
		}
		switch {
		case !counted:
		case a.Kind == "usage":
			open[key] = n
		default:
			add(a.Worker, n)
			delete(open, key)
		}
	}
	for key, n := range open {
		add(key.worker, n)
	}
	if len(by) == 0 {
		return Check{ID: id, Title: title, Status: Pass, Summary: "no token usage recorded in the recent window"}
	}
	order := make([]string, 0, len(by))
	for role := range by {
		order = append(order, role)
	}
	sort.Strings(order)
	var parts []string
	for _, role := range order {
		t := by[role]
		parts = append(parts, fmt.Sprintf("%s in=%d out=%d", role, t.in, t.out))
	}
	return Check{ID: id, Title: title, Status: Pass, Summary: strings.Join(parts, "; ")}
}
