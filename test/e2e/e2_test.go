//go:build e2e

package e2e

import (
	"context"
	"testing"
	"time"
)

// TestE2Hybrid is plan §9.3 E2: the planner (and the goals agent) on the
// scripted agent, the workers on the lab's fake upstream. The agent creates
// the task, so it holds operator access, and routes the worker role upstream
// before ARTEX's first turn reaches it.
func TestE2Hybrid(t *testing.T) {
	s := getSuite(t)
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	b := newBrain(t, ctx, labelA, s.token(labelA))
	stop := startBrain(ctx, b)
	defer stop()
	sleep(ctx, 1500*time.Millisecond)

	tid := s.createViaMCP(t, ctx, b, "E2", nil)
	if err := b.route(ctx, tid, map[string]string{"worker": "upstream"}, ""); err != nil {
		t.Fatalf("brain_route worker → upstream: %v", err)
	}
	b.task.Store(tid)
	final := s.waitTerminal(t, ctx, tid)
	stop()
	t.Logf("E2: task %d %s after %s", tid, final.Status, time.Since(start).Round(time.Second))
	reportBrainErrors(t, b)
	s.checkCompleted(t, ctx, tid)

	served := rolesServed(b)
	if !served["goals"] || !served["planner"] || served["worker"] {
		t.Errorf("the agent served roles %v, want goals and planner only", served)
	}
	me := principalOf(t, ctx, s.token(labelA))
	rows := turnLog(t, ctx, tid)
	byRoute := map[string]int{}
	for _, r := range rows {
		byRoute[r.Route]++
		switch role := sessionRole(r.Session); role {
		case "worker":
			if r.Route != "upstream" || r.Outcome != "upstreamed" {
				t.Errorf("turn log: worker turn %s #%d went %s/%s, want upstream/upstreamed", r.Session, r.Seq, r.Route, r.Outcome)
			}
		case "goals", "planner":
			if r.Route != "agent" || r.Outcome != "answered" || r.Principal != me {
				t.Errorf("turn log: %s turn %s #%d went %s/%s by %q, want agent/answered by the agent", role, r.Session, r.Seq, r.Route, r.Outcome, r.Principal)
			}
		}
	}
	if byRoute["agent"] == 0 || byRoute["upstream"] == 0 {
		t.Errorf("turn log of task %d: routes %v, want both agent and upstream", tid, byRoute)
	}
	t.Logf("E2: %d turns in the turn log, by route %v", len(rows), byRoute)
}
