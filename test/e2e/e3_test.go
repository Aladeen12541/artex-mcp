//go:build e2e

package e2e

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"artex-mcp/test/fakeagent"
)

// TestE3TakeoverAndRelease is plan §9.3 E3: in the middle of a worker
// session the serving agent releases the session to the queue, a second
// connection of the same agent takes it over and records the fact, then
// releases the session to the upstream, which finishes the worker run. The
// transcript continues across both handoffs, and no turn is lost or doubled.
func TestE3TakeoverAndRelease(t *testing.T) {
	s := getSuite(t)
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	pa, _, _ := s.profileIDs(t, ctx)

	a1 := newBrain(t, ctx, labelA, s.token(labelA))
	a2 := newBrain(t, ctx, labelA+"#2", s.token(labelA))
	var handed atomic.Bool
	var worker atomic.Value // the worker session handed over
	a1.claim = func(p fakeagent.Pending) bool { return !(p.Role == "worker" && handed.Load()) }
	a2.claim = func(p fakeagent.Pending) bool { return p.Role == "worker" && handed.Load() }
	a1.release = func(ti turnInfo) string {
		if ti.Role == "worker" && hasToolResult(ti.History, "Bash") && !hasToolResult(ti.History, "record_fact") {
			worker.Store(ti.Session)
			handed.Store(true)
			return "queue"
		}
		return ""
	}
	a2.release = func(ti turnInfo) string {
		if hasToolResult(ti.History, "record_fact") {
			return "upstream"
		}
		return ""
	}
	stop1 := startBrain(ctx, a1)
	defer stop1()
	stop2 := startBrain(ctx, a2)
	defer stop2()
	sleep(ctx, 1500*time.Millisecond)

	tk := s.newTask(t, ctx, "E3", []int64{pa}, nil)
	tid := int64(tk.ID)
	a1.task.Store(tid)
	a2.task.Store(tid)
	final := s.waitTerminal(t, ctx, tid)
	status1, statusErr := a1.tool(ctx, "brain_status", map[string]any{})
	stop1()
	stop2()
	t.Logf("E3: task %d %s after %s", tid, final.Status, time.Since(start).Round(time.Second))
	reportBrainErrors(t, a1, a2)
	s.checkCompleted(t, ctx, tid)

	sess, _ := worker.Load().(string)
	if !handed.Load() || sess == "" {
		t.Fatal("the first connection never handed the worker session over")
	}
	var a1Bash, a2Fact, a2Up bool
	for _, sv := range a1.served() {
		if sv.Session == sess && strings.Join(sv.Calls, ",") == "Bash" {
			a1Bash = true
		}
	}
	for _, sv := range a2.served() {
		if sv.Session != sess {
			t.Errorf("the second connection served %s, a session it was not handed", sv.Session)
		}
		if strings.Join(sv.Calls, ",") == "record_fact" {
			a2Fact = true
		}
		if sv.Release == "upstream" {
			a2Up = true
		}
	}
	if !a1Bash || !a2Fact || !a2Up {
		t.Errorf("handoff steps: first connection ran Bash %v; second recorded the fact %v and released to upstream %v", a1Bash, a2Fact, a2Up)
	}

	// The second connection's claim view carries the conversation so far:
	// the Bash call and its output, verbatim.
	a2.mu.Lock()
	views := append([]string(nil), a2.views[sess]...)
	a2.mu.Unlock()
	if len(views) == 0 || !strings.Contains(views[0], targetMarker) || !strings.Contains(views[0], "Bash") {
		t.Errorf("the takeover's claim view does not show the earlier Bash call and its output (%d views)", len(views))
	}

	// One turn-log record per turn of the session, numbered without gaps; the
	// last one went to the upstream after the release.
	me := principalOf(t, ctx, s.token(labelA))
	rows := turnLog(t, ctx, tid)
	var seqs []int64
	var last turnRow
	for _, r := range rows {
		if r.Session != sess {
			continue
		}
		seqs = append(seqs, r.Seq)
		last = r
		if r.Route == "agent" && (r.Principal != me || r.Outcome != "answered") {
			t.Errorf("turn log: %s #%d by %q outcome %s, want answered by the agent", r.Session, r.Seq, r.Principal, r.Outcome)
		}
	}
	for i, q := range seqs {
		if q != int64(i+1) {
			t.Errorf("turn log: %s turns numbered %v, want 1..%d once each", sess, seqs, len(seqs))
			break
		}
	}
	if len(seqs) < 3 || last.Route != "upstream" || last.Outcome != "upstreamed" {
		t.Errorf("turn log: %s has %d turns, last %s/%s; want at least 3 with the last upstream", sess, len(seqs), last.Route, last.Outcome)
	}

	// ARTEX ran the worker's Bash call and its record_fact call once each.
	acts, err := s.api.activity(ctx, tid)
	if err != nil {
		t.Fatalf("activity: %v", err)
	}
	if n := toolUses(acts, "Bash"); n != 1 {
		t.Errorf("activity: %d Bash calls, want 1", n)
	}
	if n := toolUses(acts, "record_fact"); n > 1 {
		t.Errorf("activity: %d record_fact calls, want 1", n)
	}

	if statusErr != nil || !strings.Contains(status1, sess) || !strings.Contains(status1, "pinned to upstream (") {
		t.Errorf("brain_status does not list %s as pinned to the upstream (err %v)", sess, statusErr)
	}
	t.Logf("E3: worker session %s: turns %v, handed over after Bash, released upstream after record_fact", sess, seqs)
}
