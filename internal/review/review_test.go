package review

import (
	"context"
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

func TestTokensByRole(t *testing.T) {
	f := fixture{activity: []artexdb.Activity{
		{Worker: "worker-a", InputTokens: ptr(10), OutputTokens: ptr(5)},
		{Worker: "", InputTokens: ptr(3), OutputTokens: ptr(2)}, // main/planner
	}}
	rep, _ := New().Compute(context.Background(), f, 1)
	if c := find(t, rep, "tokens_by_role"); c.Status != Pass {
		t.Fatalf("tokens check should be informational pass, got %+v", c)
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
