//go:build e2e

package e2e

import (
	"context"
	"strings"
	"testing"
	"time"
)

// TestE9AgentCreatesTask is plan §9.3 E9: the scripted agent creates a task
// with artex_task_create and its own profile; its goals turn, which ARTEX
// sends while the create call is still in flight, is served by the creator
// without an error. Assigning another agent's profile is refused.
func TestE9AgentCreatesTask(t *testing.T) {
	s := getSuite(t)
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	pa, pb, _ := s.profileIDs(t, ctx)

	b := newBrain(t, ctx, labelA, s.token(labelA))
	if _, err := b.createTask(ctx, map[string]any{
		"name": "e2e E9 refused", "goal": goalFor("E9-refused"), "llm_profile_ids": []int64{pb},
	}); err == nil {
		t.Fatalf("artex_task_create with %s's profile %d was accepted", labelB, pb)
	} else if !strings.Contains(err.Error(), `belongs to agent "`+labelB+`"`) {
		t.Errorf("artex_task_create with %s's profile: %v; want a refusal naming the owner", labelB, err)
	}

	stop := startBrain(ctx, b)
	defer stop()
	// No sleep: the creator is attached through the create call itself.
	tid := s.createViaMCP(t, ctx, b, "E9", nil)
	b.task.Store(tid)
	final := s.waitTerminal(t, ctx, tid)
	stop()
	t.Logf("E9: task %d %s after %s", tid, final.Status, time.Since(start).Round(time.Second))
	reportBrainErrors(t, b)
	s.checkCompleted(t, ctx, tid)
	s.noFailover(t, ctx, tid, pa)

	tk, err := s.api.task(ctx, tid)
	if err != nil {
		t.Fatalf("task %d: %v", tid, err)
	}
	if len(tk.LLMProfileIDs) != 1 || tk.LLMProfileIDs[0] != pa {
		t.Errorf("task %d chain %v, want the creator's profile [%d]", tid, tk.LLMProfileIDs, pa)
	}
	me := principalOf(t, ctx, s.token(labelA))
	goals := 0
	for _, r := range turnLog(t, ctx, tid) {
		if sessionRole(r.Session) == "goals" {
			goals++
			if r.Route != "agent" || r.Principal != me || r.Outcome != "answered" {
				t.Errorf("turn log: goals turn %s #%d %s/%s by %q, want agent/answered by the creator", r.Session, r.Seq, r.Route, r.Outcome, r.Principal)
			}
		}
	}
	if goals == 0 {
		t.Error("no goals turn in the turn log")
	}
	tasks, err := s.api.tasks(ctx)
	if err != nil {
		t.Fatalf("list tasks: %v", err)
	}
	for _, x := range tasks {
		if x.Name == "e2e E9 refused" {
			t.Errorf("the refused create made task %d", x.ID)
		}
	}
}
