//go:build e2e

package e2e

import (
	"context"
	"testing"
	"time"
)

// TestE5KillArtexMCPFailsOver is plan §9.3 E5: artex-mcp dies in the middle
// of a turn the agent holds. ARTEX retries, then fails the task over to the
// next profile in its chain, a direct profile on the lab's fake upstream
// (not through artex-mcp), and the task continues to the end.
func TestE5KillArtexMCPFailsOver(t *testing.T) {
	s := getSuite(t)
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	pa, _, _ := s.profileIDs(t, ctx)

	direct, err := s.api.createProfile(ctx, map[string]any{
		"name": "Lab upstream (direct, e2e)", "format": "openai", "base_url": "http://labupstream:8080/v1",
		"model": "lab-upstream", "api_key": "lab-no-key", "streaming": true, "pool_exclude": true,
	})
	if err != nil {
		t.Fatalf("create the direct profile: %v", err)
	}
	var tid int64
	t.Cleanup(func() {
		cctx, ccancel := context.WithTimeout(context.Background(), time.Minute)
		defer ccancel()
		if tid != 0 && !keepTasks() {
			_ = s.api.deleteTask(cctx, tid)
		}
		if err := s.api.deleteProfile(cctx, direct); err != nil {
			t.Logf("cleanup: delete profile %d: %v", direct, err)
		}
	})
	// artex-mcp comes back for the tests after this one, whatever happens.
	killed := false
	t.Cleanup(func() {
		if killed {
			mcpUp(t)
		}
	})

	b := newBrain(t, ctx, labelA, s.token(labelA))
	held := make(chan string, 1)
	b.release = func(ti turnInfo) string {
		if ti.Role != "planner" {
			return ""
		}
		select {
		case held <- ti.Session:
		default:
		}
		return "hold"
	}
	stop := startBrain(ctx, b)
	defer stop()
	sleep(ctx, 1500*time.Millisecond)

	tk := s.newTask(t, ctx, "E5", []int64{pa, direct}, nil)
	tid = int64(tk.ID)
	b.task.Store(tid)
	var sess string
	select {
	case sess = <-held:
	case <-ctx.Done():
		t.Fatal("the agent never got the planner turn")
	}
	sleep(ctx, 2*time.Second) // ARTEX is waiting on the committed stream
	if _, err := labExec(ctx, "docker", "kill", mcpContainer); err != nil {
		t.Fatalf("kill artex-mcp: %v", err)
	}
	killed = true
	killedAt := time.Now()
	stop() // the agent's connection is gone with the server
	t.Logf("E5: killed artex-mcp while the agent held %s", sess)

	var tkNow task
	err = waitFor(ctx, 2*time.Second, func() (bool, error) {
		k, err := s.api.task(ctx, tid)
		if err != nil {
			return false, nil
		}
		tkNow = k
		return k.ActiveLLMProfileID != nil && *k.ActiveLLMProfileID == direct, nil
	})
	if err != nil {
		t.Fatalf("task %d did not fail over to the direct profile %d: active %v, failover state %q, status %s",
			tid, direct, tkNow.ActiveLLMProfileID, tkNow.LLMFailoverState, tkNow.Status)
	}
	t.Logf("E5: failed over to the direct profile %s after the kill (failover state %q)",
		time.Since(killedAt).Round(time.Second), tkNow.LLMFailoverState)

	final := s.waitTerminal(t, ctx, tid)
	t.Logf("E5: task %d %s after %s", tid, final.Status, time.Since(start).Round(time.Second))
	s.checkCompleted(t, ctx, tid)
	if final.ActiveLLMProfileID == nil || *final.ActiveLLMProfileID != direct {
		t.Errorf("task %d finished on profile %v, want the direct profile %d", tid, final.ActiveLLMProfileID, direct)
	}
	mcpUp(t)
	killed = false
}
