//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"regexp"
	"sync"
	"testing"
	"time"
)

// e1Canary is E1's credential password, rescanned for by TestZHygiene.
var e1Canary string

// startBrain runs b.run in the background until the returned stop is called.
func startBrain(ctx context.Context, b *brain, roles ...string) (stop func()) {
	runCtx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		b.run(runCtx, roles...)
	}()
	var once sync.Once
	return func() {
		once.Do(func() {
			cancel()
			wg.Wait()
		})
	}
}

func reportBrainErrors(t *testing.T, bs ...*brain) {
	t.Helper()
	for _, b := range bs {
		for _, e := range b.errors() {
			t.Errorf("scripted agent: %s", e)
		}
	}
}

// TestE1AgentServesEveryRole is plan §9.3 E1 plus the live half of the
// Phase 0 header check and the canary hygiene check: a task created in ARTEX
// with the scripted agent's profile runs goals → planner → worker → planner
// entirely on the agent, with a credential holding a canary password.
func TestE1AgentServesEveryRole(t *testing.T) {
	s := getSuite(t)
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	defer cancel()
	pa, _, _ := s.profileIDs(t, ctx)

	b := newBrain(t, ctx, labelA, s.token(labelA))
	stop := startBrain(ctx, b)
	defer stop()
	sleep(ctx, 1500*time.Millisecond) // attached before the goals turn arrives

	e1Canary = newCanary()
	tk := s.newTask(t, ctx, "E1", []int64{pa}, []credential{{Domain: targetIP, Username: "e2e-user", Password: e1Canary, Note: "synthetic lab account"}})
	tid := int64(tk.ID)
	b.task.Store(tid)
	final := s.waitTerminal(t, ctx, tid)
	stop()
	t.Logf("E1: task %d %s after %s", tid, final.Status, time.Since(start).Round(time.Second))
	reportBrainErrors(t, b)

	c := s.checkCompleted(t, ctx, tid)

	// Every role ARTEX ran went to the agent.
	seen := map[string]bool{}
	for _, sv := range b.served() {
		seen[sv.Role] = true
	}
	for _, r := range []string{"goals", "planner", "worker"} {
		if !seen[r] {
			t.Errorf("the agent served no %s turn (served %v)", r, seen)
		}
	}

	// Header check, live half: the turn log holds ARTEX's real session ids,
	// in its formats, with this task's exploration and intent ids.
	rows := turnLog(t, ctx, tid)
	st, err := status(ctx, s.token(labelA))
	if err != nil {
		t.Fatalf("status.json: %v", err)
	}
	want := map[string]bool{
		fmt.Sprintf("exp%d-goals", tk.ExplorationID):                false,
		fmt.Sprintf("exp%d-planner", tk.ExplorationID):              false,
		fmt.Sprintf("exp%d-worker-i%d", tk.ExplorationID, c.Intent): false,
	}
	sessionRE := regexp.MustCompile(fmt.Sprintf(`^exp%d-(goals|planner|worker-i\d+|main(-s\d+)?|compactor|btw-\w+)$`, tk.ExplorationID))
	for _, r := range rows {
		if !sessionRE.MatchString(r.Session) {
			t.Errorf("turn log: task %d session %q is not an ARTEX session id of exploration %d", tid, r.Session, tk.ExplorationID)
		}
		if _, ok := want[r.Session]; ok {
			want[r.Session] = true
			if r.Route != "agent" || r.Principal != st.Principal || r.Outcome != "answered" {
				t.Errorf("turn log: %s seq %d route %s principal %s outcome %s, want agent/%s/answered", r.Session, r.Seq, r.Route, r.Principal, r.Outcome, st.Principal)
			}
		}
	}
	for sid, ok := range want {
		if !ok {
			t.Errorf("turn log: no turn for session %s", sid)
		}
	}
	t.Logf("E1: %d turns in the turn log, sessions %v", len(rows), keys(want))
	found := false
	for _, tl := range st.Tasks {
		if tl.TaskID == tid {
			found = tl.Turns == len(rows) && tl.ByRoute["agent"] > 0
			t.Logf("E1: status.json task %d: %d turns, by route %v", tid, tl.Turns, tl.ByRoute)
		}
	}
	if !found {
		t.Errorf("status.json does not show task %d's %d turns", tid, len(rows))
	}

	checkCanary(t, ctx, e1Canary, "after E1")
}

func keys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
