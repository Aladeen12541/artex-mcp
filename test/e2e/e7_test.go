//go:build e2e

package e2e

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestE7TwoAgentsByLabel is plan §9.3 E7: two scripted agents with different
// labels on one task. The planner is routed to agent:codex, everything else
// stays with agent:claude-code (the task's profile). Each agent takes only
// its own roles, and codex's attempt to claim a worker session is refused.
func TestE7TwoAgentsByLabel(t *testing.T) {
	s := getSuite(t)
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	a := newBrain(t, ctx, labelA, s.token(labelA))
	b := newBrain(t, ctx, labelB, s.token(labelB))
	var mu sync.Mutex
	var refusal string
	tried := false
	a.release = func(ti turnInfo) string {
		mu.Lock()
		defer mu.Unlock()
		if ti.Role == "worker" && !tried {
			tried = true
			// codex tries to take the worker session claude-code holds.
			_, err := b.tool(ctx, "brain_claim", map[string]any{"session": ti.Session})
			if err == nil {
				refusal = "(claimed)"
			} else {
				refusal = err.Error()
			}
		}
		return ""
	}
	stopA := startBrain(ctx, a)
	defer stopA()
	stopB := startBrain(ctx, b)
	defer stopB()
	sleep(ctx, 1500*time.Millisecond)

	tid := s.createViaMCP(t, ctx, a, "E7", nil)
	if err := a.route(ctx, tid, map[string]string{"planner": "agent:" + labelB}, ""); err != nil {
		t.Fatalf("brain_route planner → agent:%s: %v", labelB, err)
	}
	a.task.Store(tid)
	b.task.Store(tid)
	final := s.waitTerminal(t, ctx, tid)
	stopA()
	stopB()
	t.Logf("E7: task %d %s after %s", tid, final.Status, time.Since(start).Round(time.Second))
	reportBrainErrors(t, a, b)
	s.checkCompleted(t, ctx, tid)

	ra, rb := rolesServed(a), rolesServed(b)
	if !ra["goals"] || !ra["worker"] || ra["planner"] {
		t.Errorf("%s served roles %v, want goals and worker only", labelA, ra)
	}
	if !rb["planner"] || len(rb) != 1 {
		t.Errorf("%s served roles %v, want planner only", labelB, rb)
	}
	mu.Lock()
	if !strings.Contains(refusal, `addressed to agent "`+labelA+`"`) {
		t.Errorf("%s's claim of a %s worker session: %q, want an access refusal", labelB, labelA, refusal)
	}
	mu.Unlock()

	pa, pb := principalOf(t, ctx, s.token(labelA)), principalOf(t, ctx, s.token(labelB))
	for _, r := range turnLog(t, ctx, tid) {
		want := pa
		if sessionRole(r.Session) == "planner" {
			want = pb
		}
		if r.Route != "agent" || r.Principal != want {
			t.Errorf("turn log: %s #%d %s by %q, want agent by %q", r.Session, r.Seq, r.Route, r.Principal, want)
		}
	}
	t.Logf("E7: %s served %v, %s served %v; %s's claim of the worker session was refused", labelA, keys(ra), labelB, keys(rb), labelB)
}
