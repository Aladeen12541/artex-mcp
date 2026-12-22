//go:build e2e

package e2e

import (
	"context"
	"strings"
	"testing"
	"time"
)

// labLeaseTTL is brain.lease_ttl in lab/mcp-config.yaml.
const labLeaseTTL = 45 * time.Second

// TestLeaseExpiryFallsBack: an agent claims a turn and goes silent. Its lease
// expires after lease_ttl, the turn goes back to the queue, and when no agent
// claims it within attach_timeout, the task's on_absent (upstream) answers
// it, into the stream ARTEX already holds open. The agent's lease is gone,
// and ARTEX sees no error.
func TestLeaseExpiryFallsBack(t *testing.T) {
	s := getSuite(t)
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	pa, _, _ := s.profileIDs(t, ctx)

	b := newBrain(t, ctx, labelA, s.token(labelA))
	type heldTurn struct{ session, lease string }
	held := make(chan heldTurn, 1)
	b.release = func(ti turnInfo) string {
		if ti.Role != "planner" {
			return ""
		}
		select {
		case held <- heldTurn{ti.Session, ti.Lease}:
		default:
		}
		return "hold" // silent from here on: no call renews the lease
	}
	stop := startBrain(ctx, b)
	defer stop()
	sleep(ctx, 1500*time.Millisecond)

	tid := s.createViaMCP(t, ctx, b, "lease expiry", nil)
	if err := b.route(ctx, tid, nil, "upstream"); err != nil {
		t.Fatalf("brain_route on_absent=upstream: %v", err)
	}
	b.task.Store(tid)
	var h heldTurn
	select {
	case h = <-held:
	case <-ctx.Done():
		t.Fatal("the agent never claimed a planner turn")
	}
	heldAt := time.Now()
	t.Logf("lease: the agent claimed %s and went silent", h.session)

	var first turnRow
	err := waitFor(ctx, 3*time.Second, func() (bool, error) {
		for _, r := range turnLog(t, ctx, tid) {
			if r.Session == h.session {
				first = r
				return true, nil
			}
		}
		return false, nil
	})
	if err != nil {
		t.Fatalf("the held planner turn never ended: %v", err)
	}
	t.Logf("lease: the held turn ended %s after the agent went silent", time.Since(heldAt).Round(time.Second))
	// The rest of the planner's turns need no fallback to prove anything.
	if err := b.route(ctx, tid, map[string]string{"planner": "upstream"}, ""); err != nil {
		t.Fatalf("brain_route planner → upstream: %v", err)
	}
	_, waitErr := b.tool(ctx, "brain_wait", map[string]any{"session": h.session, "lease": h.lease, "wait_s": 0})

	final := s.waitTerminal(t, ctx, tid)
	stop()
	t.Logf("lease: task %d %s after %s", tid, final.Status, time.Since(start).Round(time.Second))
	reportBrainErrors(t, b)
	s.checkCompleted(t, ctx, tid)
	s.noFailover(t, ctx, tid, pa)

	me := principalOf(t, ctx, s.token(labelA))
	d := first.Ended.Sub(first.Started)
	lo, hi := labLeaseTTL+labAttachTimeout-2*time.Second, labLeaseTTL+labAttachTimeout+25*time.Second
	if first.Route != "upstream" || first.Outcome != "upstreamed" || first.Principal != me || d < lo || d > hi {
		t.Errorf("held turn %s #%d: %s/%s by %q after %s; want upstream/upstreamed, claimed by the agent, after lease_ttl + attach_timeout (%s..%s)",
			first.Session, first.Seq, first.Route, first.Outcome, first.Principal, d.Round(time.Second), lo, hi)
	} else {
		t.Logf("lease: %s #%d answered upstream %s after ARTEX sent it (lease_ttl %s + attach_timeout %s)",
			first.Session, first.Seq, d.Round(time.Second), labLeaseTTL, labAttachTimeout)
	}
	if waitErr == nil || !strings.Contains(waitErr.Error(), "lease expired") {
		t.Errorf("the silent agent's old lease: brain_wait = %v, want lease expired", waitErr)
	}
}
