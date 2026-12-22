//go:build e2e

package e2e

import (
	"context"
	"testing"
	"time"

	"artex-mcp/test/fakeagent"
)

// labAttachTimeout is routing.attach_timeout in lab/mcp-config.yaml.
const labAttachTimeout = 30 * time.Second

// TestE4OnAbsentUpstream is plan §9.3 E4 with on_absent=upstream, both ways
// a turn finds no agent:
//   - the planner is routed to agent:codex, which is not attached (codex does
//     not poll): its turns go to the upstream at once;
//   - the worker stays on agent:claude-code, which is attached (it polls) but
//     claims only goals turns: the worker's first turn goes to the upstream
//     after attach_timeout.
//
// ARTEX sees no error either way: the task completes on its first profile.
func TestE4OnAbsentUpstream(t *testing.T) {
	s := getSuite(t)
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	pa, _, _ := s.profileIDs(t, ctx)

	b := newBrain(t, ctx, labelA, s.token(labelA))
	b.claim = func(p fakeagent.Pending) bool { return p.Role == "goals" }
	stop := startBrain(ctx, b)
	defer stop()
	sleep(ctx, 1500*time.Millisecond)

	tid := s.createViaMCP(t, ctx, b, "E4", nil)
	if err := b.route(ctx, tid, map[string]string{"planner": "agent:" + labelB}, "upstream"); err != nil {
		t.Fatalf("brain_route: %v", err)
	}
	b.task.Store(tid)

	// Once the worker's first turn has fallen back, send the rest of the
	// worker's turns upstream directly rather than wait attach_timeout each.
	var firstWorker turnRow
	err := waitFor(ctx, 3*time.Second, func() (bool, error) {
		for _, r := range turnLog(t, ctx, tid) {
			if sessionRole(r.Session) == "worker" {
				firstWorker = r
				return true, nil
			}
		}
		return false, nil
	})
	if err != nil {
		t.Fatalf("no worker turn of task %d reached the turn log: %v", tid, err)
	}
	if err := b.route(ctx, tid, map[string]string{"worker": "upstream"}, ""); err != nil {
		t.Fatalf("brain_route worker → upstream: %v", err)
	}
	final := s.waitTerminal(t, ctx, tid)
	stop()
	t.Logf("E4: task %d %s after %s", tid, final.Status, time.Since(start).Round(time.Second))
	reportBrainErrors(t, b)
	s.checkCompleted(t, ctx, tid)
	s.noFailover(t, ctx, tid, pa)

	if got := rolesServed(b); len(got) != 1 || !got["goals"] {
		t.Errorf("the agent served roles %v, want goals only", got)
	}
	if d := firstWorker.Ended.Sub(firstWorker.Started); firstWorker.Route != "upstream" || firstWorker.Outcome != "upstreamed" ||
		d < labAttachTimeout-time.Second || d > labAttachTimeout+20*time.Second {
		t.Errorf("worker turn %s #%d: %s/%s after %s; want upstream/upstreamed after attach_timeout (%s)",
			firstWorker.Session, firstWorker.Seq, firstWorker.Route, firstWorker.Outcome, d.Round(time.Millisecond), labAttachTimeout)
	} else {
		t.Logf("E4: the attached agent did not claim worker turn %s #%d; the upstream answered it after %s",
			firstWorker.Session, firstWorker.Seq, d.Round(100*time.Millisecond))
	}
	planner := 0
	for _, r := range turnLog(t, ctx, tid) {
		if sessionRole(r.Session) != "planner" {
			continue
		}
		planner++
		if d := r.Ended.Sub(r.Started); r.Route != "upstream" || r.Outcome != "upstreamed" || d > 10*time.Second {
			t.Errorf("planner turn %s #%d: %s/%s after %s; want upstream/upstreamed at once (codex is not attached)",
				r.Session, r.Seq, r.Route, r.Outcome, d.Round(time.Millisecond))
		}
	}
	if planner == 0 {
		t.Error("no planner turn in the turn log")
	}
	t.Logf("E4: %d planner turns went upstream at once", planner)
}
