//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestE6ApprovalResumes is plan §9.3 E6: an ARTEX intercept rule with
// action=ask holds the worker's curl. The agent's brain_wait reports
// "waiting_on: approval #<id>", the human approves the item in ARTEX (here
// through the same API the UI uses), and the turn resumes to the end.
func TestE6ApprovalResumes(t *testing.T) {
	s := getSuite(t)
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	pa, _, _ := s.profileIDs(t, ctx)

	rid, err := s.api.addRule(ctx, interceptRule{
		Name: "e2e E6: ask before curl", Enabled: true, Priority: 100,
		MatchTarget: "tool_input", MatchType: "argv", Pattern: `["curl"]`, Action: "ask",
		Message: "artex-mcp e2e E6 approval",
	})
	if err != nil {
		t.Fatalf("add the intercept rule: %v", err)
	}
	t.Cleanup(func() {
		cctx, ccancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer ccancel()
		if err := s.api.deleteRule(cctx, rid); err != nil {
			t.Errorf("cleanup: delete intercept rule %d (it applies to every task): %v", rid, err)
		}
	})

	b := newBrain(t, ctx, labelA, s.token(labelA))
	var mu sync.Mutex
	var approved []int64
	var problems []string
	b.onApproval = func(ctx context.Context, task, approval int64) {
		items, err := s.api.pendingItems(ctx, task)
		mu.Lock()
		defer mu.Unlock()
		if err != nil {
			problems = append(problems, fmt.Sprintf("list pending approvals: %v", err))
			return
		}
		if !slices.ContainsFunc(items, func(it interceptItem) bool { return int64(it.ID) == approval && it.ToolName == "Bash" }) {
			problems = append(problems, fmt.Sprintf("approval #%d is not a pending Bash item of task %d (%d pending)", approval, task, len(items)))
		}
		if err := s.api.decide(ctx, approval, "allowed"); err != nil {
			problems = append(problems, fmt.Sprintf("approve #%d: %v", approval, err))
			return
		}
		approved = append(approved, approval)
	}
	stop := startBrain(ctx, b)
	defer stop()
	sleep(ctx, 1500*time.Millisecond)

	tk := s.newTask(t, ctx, "E6", []int64{pa}, nil)
	tid := int64(tk.ID)
	b.task.Store(tid)
	final := s.waitTerminal(t, ctx, tid)
	stop()
	t.Logf("E6: task %d %s after %s", tid, final.Status, time.Since(start).Round(time.Second))
	reportBrainErrors(t, b)
	s.checkCompleted(t, ctx, tid)

	mu.Lock()
	defer mu.Unlock()
	for _, p := range problems {
		t.Error(p)
	}
	if len(approved) == 0 {
		t.Fatal("brain_wait never reported an approval the curl call waited on")
	}
	b.mu.Lock()
	running := append([]string(nil), b.running...)
	b.mu.Unlock()
	want := fmt.Sprintf("waiting_on: approval #%d", approved[0])
	if !slices.ContainsFunc(running, func(r string) bool { return strings.Contains(r, want) }) {
		t.Errorf("no running result says %q", want)
	}
	t.Logf("E6: brain_wait reported %q; approved in ARTEX, the turn resumed", want)
}
