package review

import (
	"context"
	"slices"
	"strings"
	"testing"

	"artex-mcp/internal/artexapi"
	"artex-mcp/internal/artexdb"
)

// fixture implements Data from in-memory records. dbErr, when set, is returned
// by the database-backed methods to model a missing read-only database.
type fixture struct {
	goals       []artexdb.Goal
	facts       []artexdb.Fact
	nodes       []artexdb.FindingNode
	intents     []artexdb.Intent
	activity    []artexdb.Activity
	approvals   []artexapi.InterceptItem
	apiFindings []artexapi.Finding
	dbErr       error
}

func (f fixture) Goals(context.Context, int64) ([]artexdb.Goal, error) {
	return f.goals, f.dbErr
}
func (f fixture) Facts(context.Context, int64) ([]artexdb.Fact, error) {
	return f.facts, f.dbErr
}
func (f fixture) FindingNodes(context.Context, int64) ([]artexdb.FindingNode, error) {
	return f.nodes, f.dbErr
}
func (f fixture) Intents(context.Context, int64) ([]artexdb.Intent, error) {
	return f.intents, f.dbErr
}
func (f fixture) Activity(context.Context, int64) ([]artexdb.Activity, error) {
	return f.activity, f.dbErr
}
func (f fixture) Approvals(context.Context, int64) ([]artexapi.InterceptItem, error) {
	return f.approvals, nil
}
func (f fixture) APIFindings(context.Context, int64) ([]artexapi.Finding, error) {
	return f.apiFindings, nil
}

func ptr(n int) *int { return &n }

func find(t *testing.T, r Report, id string) Check {
	t.Helper()
	for _, c := range r.Checks {
		if c.ID == id {
			return c
		}
	}
	t.Fatalf("check %q not found", id)
	return Check{}
}

func TestComputeAllClean(t *testing.T) {
	f := fixture{
		goals:       []artexdb.Goal{{ID: 1, State: "met", ProofIDs: []int64{10}}},
		facts:       []artexdb.Fact{{ID: 2, State: "confirmed", Provenance: "recorded_activity", ProvenanceActivityID: 5}},
		intents:     []artexdb.Intent{{ID: 3, State: "done"}},
		apiFindings: []artexapi.Finding{{ID: artexapi.ID(4), VerificationStatus: "verified", TrafficCount: 2}},
	}
	rep, err := New().Compute(context.Background(), f, 100)
	if err != nil {
		t.Fatal(err)
	}
	if rep.TaskID != 100 {
		t.Fatalf("task id = %d", rep.TaskID)
	}
	pass, warn, fail, skip := rep.Counts()
	if fail != 0 || warn != 0 || skip != 0 {
		t.Fatalf("want all pass, got pass=%d warn=%d fail=%d skip=%d", pass, warn, fail, skip)
	}
}

func TestGoalsUnprovenFails(t *testing.T) {
	f := fixture{goals: []artexdb.Goal{{ID: 7, State: "met"}}} // no ProofIDs
	rep, _ := New().Compute(context.Background(), f, 1)
	c := find(t, rep, "goals_unproven")
	if c.Status != Fail || len(c.IDs) != 1 || c.IDs[0] != 7 {
		t.Fatalf("want fail on goal 7, got %+v", c)
	}
}

func TestGoalsWaivedWarns(t *testing.T) {
	f := fixture{goals: []artexdb.Goal{{ID: 8, State: "open", WaivedByOperator: true}}}
	rep, _ := New().Compute(context.Background(), f, 1)
	if c := find(t, rep, "goals_unproven"); c.Status != Warn {
		t.Fatalf("want warn, got %+v", c)
	}
}

func TestFactsUnbackedWarns(t *testing.T) {
	f := fixture{facts: []artexdb.Fact{
		{ID: 1, State: "confirmed", Provenance: "recorded_activity", ProvenanceActivityID: 9},
		{ID: 2, State: "confirmed", Provenance: "inference"}, // unbacked
		{ID: 3, State: "dismissed"},                          // ignored
	}}
	rep, _ := New().Compute(context.Background(), f, 1)
	c := find(t, rep, "facts_unbacked")
	if c.Status != Warn || len(c.IDs) != 1 || c.IDs[0] != 2 {
		t.Fatalf("want warn on fact 2, got %+v", c)
	}
}

// ARTEX seeds every task with an origin fact (its root, no claim), and checks
// an operator's statement against the recorded message itself.
func TestFactsNotClaimedByAnAgentAreNotFlagged(t *testing.T) {
	f := fixture{facts: []artexdb.Fact{
		{ID: 1, State: "origin", Origin: "system"},
		{ID: 2, State: "confirmed", Provenance: "recorded_activity", ProvenanceActivityID: 9},
		{ID: 3, State: "confirmed", Provenance: "recorded_activity"}, // backed by a refusal ARTEX recorded
		{ID: 4, State: "confirmed", Provenance: "operator_input"},
		{ID: 5, State: "confirmed", Origin: "system", Source: "tool_output"}, // ARTEX's own fingerprint of the target
	}}
	rep, _ := New().Compute(context.Background(), f, 1)
	if c := find(t, rep, "facts_unbacked"); c.Status != Pass || c.Summary != "all 3 fact(s) are backed: 2 by recorded tool output, 1 by an operator's message" {
		t.Errorf("want pass on 3 facts, got %+v", c)
	}
	rep, _ = New().Compute(context.Background(), fixture{facts: f.facts[:1]}, 1)
	if c := find(t, rep, "facts_unbacked"); c.Status != Pass || c.Summary != "no facts recorded" {
		t.Errorf("a new task: %+v", c)
	}
}

// For a target_response fact ARTEX takes the record_fact call itself as the
// record of its evidence: that is the agent quoting itself, not a tool result.
func TestFactCitingItsOwnCallIsFlagged(t *testing.T) {
	f := fixture{facts: []artexdb.Fact{
		{ID: 1, State: "confirmed", Source: "tool_output", Provenance: "recorded_activity", ProvenanceActivityID: 9, ProvenanceKind: "tool_result"},
		{ID: 2, State: "confirmed", Source: "target_response", Provenance: "recorded_activity", ProvenanceActivityID: 10, ProvenanceKind: "tool_use"},
		{ID: 3, State: "confirmed", Source: "tool_output", Provenance: "recorded_activity", ProvenanceActivityID: 11, ProvenanceKind: "oob_callback"},
	}}
	rep, _ := New().Compute(context.Background(), f, 1)
	c := find(t, rep, "facts_unbacked")
	if c.Status != Warn || !slices.Equal(c.IDs, []int64{2}) || !strings.Contains(c.Summary, "1 of them cite(s) only the agent's own words") {
		t.Errorf("want warn on fact 2, got %+v", c)
	}
}

func TestIntentsBlockedWarns(t *testing.T) {
	f := fixture{intents: []artexdb.Intent{{ID: 5, State: "blocked"}, {ID: 6, State: "done"}}}
	rep, _ := New().Compute(context.Background(), f, 1)
	c := find(t, rep, "intents_unfinished")
	if c.Status != Warn || len(c.IDs) != 1 || c.IDs[0] != 5 {
		t.Fatalf("want warn on intent 5, got %+v", c)
	}
}

func TestFindingsUnverifiedWarns(t *testing.T) {
	f := fixture{apiFindings: []artexapi.Finding{
		{ID: artexapi.ID(1), VerificationStatus: "verified", TrafficCount: 1},
		{ID: artexapi.ID(2), VerificationStatus: "unverified", TrafficCount: 0},
		{ID: artexapi.ID(3), Inherited: true}, // inherited: skipped
	}}
	rep, _ := New().Compute(context.Background(), f, 1)
	c := find(t, rep, "findings_unverified")
	if c.Status != Warn || len(c.IDs) != 1 || c.IDs[0] != 2 {
		t.Fatalf("want warn on finding 2, got %+v", c)
	}
}

// A finding settled as a false positive or a duplicate claims nothing.
func TestSettledFindingsAreNotFlagged(t *testing.T) {
	f := fixture{apiFindings: []artexapi.Finding{
		{ID: artexapi.ID(1), Status: "false_positive", VerificationStatus: "unverified"},
		{ID: artexapi.ID(2), Status: "duplicate", VerificationStatus: "unverified"},
		{ID: artexapi.ID(3), Status: "pending", VerificationStatus: "false_positive"},
		{ID: artexapi.ID(4), Status: "pending", VerificationStatus: "verified", TrafficCount: 1},
		{ID: artexapi.ID(5), Inherited: true},
	}}
	rep, _ := New().Compute(context.Background(), f, 1)
	if c := find(t, rep, "findings_unverified"); c.Status != Pass || c.Summary != "all 1 finding(s) are verified with bound traffic" {
		t.Errorf("want pass on 1 finding, got %+v", c)
	}
}

// ARTEX records each call twice, a tool_use row and a tool_result row that both
// name the tool: only the result says whether the call failed.
func TestErrorRateCountsCallsOnce(t *testing.T) {
	calls := func(node int64, n, failed int) (acts []artexdb.Activity) {
		for i := range n {
			acts = append(acts, artexdb.Activity{NodeID: node, Kind: "tool_use", Tool: "Bash"},
				artexdb.Activity{NodeID: node, Kind: "tool_result", Tool: "Bash", IsError: i < failed})
		}
		return acts
	}
	acts := append(calls(11, 10, 6), calls(12, 4, 4)...) // node 12: fewer than 5 calls
	rep, _ := New().Compute(context.Background(), fixture{activity: acts}, 1)
	if c := find(t, rep, "errors_heavy"); c.Status != Warn || len(c.IDs) != 1 || c.IDs[0] != 11 {
		t.Errorf("6 of 10 calls failed on node 11, got %+v", c)
	}
}

func TestErrorsHeavyWarns(t *testing.T) {
	var acts []artexdb.Activity
	// Node 11: 6 tool rows, 3 errors (0.5 >= 0.34) → flagged.
	for i := 0; i < 6; i++ {
		acts = append(acts, artexdb.Activity{NodeID: 11, Kind: "tool_result", Tool: "Bash", IsError: i < 3})
	}
	// Node 12: 6 tool rows, 1 error → fine.
	for i := 0; i < 6; i++ {
		acts = append(acts, artexdb.Activity{NodeID: 12, Kind: "tool_result", Tool: "Bash", IsError: i < 1})
	}
	rep, _ := New().Compute(context.Background(), fixture{activity: acts}, 1)
	c := find(t, rep, "errors_heavy")
	if c.Status != Warn || len(c.IDs) != 1 || c.IDs[0] != 11 {
		t.Fatalf("want warn on node 11, got %+v", c)
	}
}

func TestApprovalsPendingWarns(t *testing.T) {
	f := fixture{approvals: []artexapi.InterceptItem{
		{ID: artexapi.ID(1), Status: "pending"},
		{ID: artexapi.ID(2), Status: "allowed"},
	}}
	rep, _ := New().Compute(context.Background(), f, 1)
	c := find(t, rep, "approvals_pending")
	if c.Status != Warn || len(c.IDs) != 1 || c.IDs[0] != 1 {
		t.Fatalf("want warn on approval 1, got %+v", c)
	}
}

// ARTEX's usage rows count up over a run, and the run's result row holds its
// total: a run counts once. A run with no result yet counts its last usage row.
func TestTokensByRole(t *testing.T) {
	row := func(node int64, worker, kind string, in, out int) artexdb.Activity {
		return artexdb.Activity{NodeID: node, Worker: worker, Kind: kind, InputTokens: ptr(in), OutputTokens: ptr(out)}
	}
	f := fixture{activity: []artexdb.Activity{
		row(5, "worker", "usage", 100, 10),
		row(6, "worker", "usage", 1000, 100), // another intent, still running
		row(5, "worker", "usage", 200, 20),
		{NodeID: 5, Worker: "worker", Kind: "tool_result", Tool: "Bash"},
		row(5, "worker", "result", 300, 30),
		row(5, "worker", "usage", 7, 7), // the same intent, run again
		row(5, "worker", "result", 10, 10),
		row(6, "worker", "usage", 2000, 200),
		row(0, "", "usage", 1, 1),
		row(0, "", "result", 3, 2),
	}}
	rep, _ := New().Compute(context.Background(), f, 1)
	if c := find(t, rep, "tokens_by_role"); c.Status != Pass || c.Summary != "main/planner in=3 out=2; worker in=2310 out=240" {
		t.Fatalf("tokens = %+v", c)
	}
}

func TestGraphChecksSkippedWithoutDB(t *testing.T) {
	// dbErr models a missing read-only database: graph checks skip, API checks run.
	f := fixture{
		dbErr:       ErrNoDB,
		approvals:   []artexapi.InterceptItem{{ID: artexapi.ID(1), Status: "pending"}},
		apiFindings: []artexapi.Finding{{ID: artexapi.ID(2), VerificationStatus: "verified", TrafficCount: 1}},
	}
	rep, _ := New().Compute(context.Background(), f, 1)
	for _, gid := range []string{"facts_unbacked", "goals_unproven", "intents_unfinished", "errors_heavy", "tokens_by_role"} {
		if c := find(t, rep, gid); c.Status != Skip {
			t.Fatalf("%s should skip without a database, got %+v", gid, c)
		}
	}
	// API-backed checks are unaffected.
	if c := find(t, rep, "approvals_pending"); c.Status != Warn {
		t.Fatalf("approvals should still warn, got %+v", c)
	}
	if c := find(t, rep, "findings_unverified"); c.Status != Pass {
		t.Fatalf("findings should still run, got %+v", c)
	}
}
