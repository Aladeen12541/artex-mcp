//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestE8UITaskAutoAccess is plan §9.3 E8: a human creates a task in ARTEX
// (through the API the UI uses) with the scripted agent's profile. The agent
// gets access automatically and serves the goals turn; a second agent cannot
// see the task. The human then switches the task to the upstream profile
// ("<model> (via MCP)"), and the next turn goes to the upstream.
func TestE8UITaskAutoAccess(t *testing.T) {
	s := getSuite(t)
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	pa, _, up := s.profileIDs(t, ctx)

	a := newBrain(t, ctx, labelA, s.token(labelA))
	other := newBrain(t, ctx, labelB, s.token(labelB))
	var once sync.Once
	var switched time.Time
	var switchErr error
	a.release = func(ti turnInfo) string {
		// The goals agent has set the goals: switch the task's chain before
		// answering, so the planner's first call uses the new profile.
		if ti.Role == "goals" && hasToolResult(ti.History, "set_goals") {
			once.Do(func() {
				switchErr = s.api.setTaskLLM(ctx, ti.Task, []int64{up})
				switched = time.Now()
			})
		}
		return ""
	}
	stop := startBrain(ctx, a)
	defer stop()
	sleep(ctx, 1500*time.Millisecond)

	tk := s.newTask(t, ctx, "E8", []int64{pa}, nil)
	tid := int64(tk.ID)
	a.task.Store(tid)

	// The second agent cannot see the task, while it runs.
	if text, err := other.tool(ctx, "artex_tasks", map[string]any{}); err != nil {
		t.Errorf("%s: artex_tasks: %v", labelB, err)
	} else if strings.Contains(text, fmt.Sprintf("#%d ", tid)) {
		t.Errorf("%s sees task %d in artex_tasks", labelB, tid)
	}
	if _, err := other.tool(ctx, "artex_task", map[string]any{"task": tid}); err == nil || !strings.Contains(err.Error(), "access denied") {
		t.Errorf("%s: artex_task(%d) = %v, want access denied", labelB, tid, err)
	}
	if text, err := other.tool(ctx, "brain_next", map[string]any{"task": tid, "wait_s": 2}); err != nil || strings.Contains(text, "claimable session(s)") {
		t.Errorf("%s: brain_next(task %d) = %q, %v; want nothing claimable", labelB, tid, clip(text, 120), err)
	}

	final := s.waitTerminal(t, ctx, tid)
	stop()
	t.Logf("E8: task %d %s after %s", tid, final.Status, time.Since(start).Round(time.Second))
	reportBrainErrors(t, a)
	s.checkCompleted(t, ctx, tid)
	if switchErr != nil || switched.IsZero() {
		t.Fatalf("switching task %d to the upstream profile: %v (switched %v)", tid, switchErr, !switched.IsZero())
	}

	// The agent got access with the first turn addressed to it.
	if _, err := a.tool(ctx, "artex_task", map[string]any{"task": tid}); err != nil {
		t.Errorf("%s: artex_task(%d): %v; want the automatic review access", labelA, tid, err)
	}
	if got := rolesServed(a); !got["goals"] || len(got) != 1 {
		t.Errorf("the agent served roles %v, want goals only (the planner runs after the switch)", got)
	}
	me := principalOf(t, ctx, s.token(labelA))
	var goals, after int
	for _, r := range turnLog(t, ctx, tid) {
		switch {
		case sessionRole(r.Session) == "goals":
			goals++
			if r.Route != "agent" || r.Principal != me || r.Outcome != "answered" {
				t.Errorf("turn log: goals turn %s #%d %s/%s by %q, want agent/answered by the agent", r.Session, r.Seq, r.Route, r.Outcome, r.Principal)
			}
		case r.Started.After(switched):
			after++
			if r.Route != "upstream" || r.Outcome != "upstreamed" {
				t.Errorf("turn log: %s #%d after the switch went %s/%s, want upstream", r.Session, r.Seq, r.Route, r.Outcome)
			}
		}
	}
	if goals == 0 || after == 0 {
		t.Errorf("turn log: %d goals turns and %d turns after the switch; want both", goals, after)
	}
	t.Logf("E8: %d goals turns on the agent, %d turns after the switch, all upstream", goals, after)
}
