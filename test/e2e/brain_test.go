//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"artex-mcp/test/fakeagent"
	"artex-mcp/test/labscript"
)

// script is the lab script every scripted agent and labupstream play.
var script = labscript.Script{Target: targetURL, Evidence: "artex-lab-target-marker-"}

// mcpErrors keeps the text of every MCP error result the suite saw, for the
// canary check. It is never printed.
var mcpErrors struct {
	sync.Mutex
	texts []string
}

func noteError(text string) {
	mcpErrors.Lock()
	mcpErrors.texts = append(mcpErrors.texts, text)
	mcpErrors.Unlock()
}

// served is one thing a scripted agent did in a session.
type served struct {
	Session string
	Role    string
	Task    int64
	Calls   []string // tool names replied
	Text    bool     // replied with text
	Release string   // released the session (queue|upstream) instead of replying
}

// turnInfo is what a release hook sees before a reply.
type turnInfo struct {
	Session string
	Lease   string
	Role    string
	Task    int64
	History []labscript.Message
}

// brain is one scripted agent: an MCP connection with an agent token that
// serves sessions with the lab script through artex-mcp's brain tools.
type brain struct {
	t     *testing.T
	label string
	a     *fakeagent.Agent

	task atomic.Int64 // serve only this task's sessions (0: none yet)

	// claim, when set, picks the listed sessions the agent claims; it still
	// polls for the others, so it stays attached for them.
	claim func(fakeagent.Pending) bool
	// release, when set, may hand a turn back instead of replying: "queue"
	// or "upstream"; or "hold" keeps the lease and goes silent.
	release func(turnInfo) string
	// onApproval is called once per ARTEX approval a running turn waits on.
	onApproval func(ctx context.Context, task, approval int64)

	mu       sync.Mutex
	active   map[string]bool
	log      []served
	views    map[string][]string // session → claim/delta views, in order
	errs     []string            // short descriptions of unexpected errors
	running  []string            // running results that named an approval
	seenAppr map[int64]bool
}

func newBrain(t *testing.T, ctx context.Context, label, token string) *brain {
	t.Helper()
	a, err := fakeagent.Connect(ctx, mcpEndpoint, token)
	if err != nil {
		t.Fatalf("connect %s: %v", label, err)
	}
	b := &brain{t: t, label: label, a: a, active: map[string]bool{}, views: map[string][]string{}, seenAppr: map[int64]bool{}}
	t.Cleanup(func() {
		_ = a.Close()
		b.mu.Lock()
		defer b.mu.Unlock()
		var steps []string
		for _, s := range b.log {
			switch {
			case s.Release != "":
				steps = append(steps, sprintf("%s:release→%s", s.Session, s.Release))
			case len(s.Calls) > 0:
				steps = append(steps, sprintf("%s:%s", s.Session, strings.Join(s.Calls, "+")))
			default:
				steps = append(steps, s.Session+":text")
			}
		}
		t.Logf("agent %s served %d turns: %s", label, len(b.log), strings.Join(steps, " "))
		for _, e := range b.errs {
			t.Logf("agent %s: %s", label, e)
		}
	})
	return b
}

func (b *brain) fail(format string, args ...any) {
	b.mu.Lock()
	b.errs = append(b.errs, b.label+": "+redact(sprintf(format, args...)))
	b.mu.Unlock()
}

// redact keeps E1's canary out of anything the suite prints.
func redact(s string) string {
	if e1Canary != "" {
		s = strings.ReplaceAll(s, e1Canary, "<canary>")
	}
	if len(s) > 300 {
		s = s[:300] + "…"
	}
	return s
}

func (b *brain) record(s served) {
	b.mu.Lock()
	b.log = append(b.log, s)
	b.mu.Unlock()
}

func (b *brain) addView(session, text string) {
	b.mu.Lock()
	b.views[session] = append(b.views[session], text)
	b.mu.Unlock()
}

// call invokes an MCP tool and notes an error result.
func (b *brain) call(ctx context.Context, name string, args map[string]any) (fakeagent.Result, error) {
	r, err := b.a.Call(ctx, name, args)
	if err == nil && r.IsError {
		noteError(r.Text)
	}
	return r, err
}

// served returns a copy of the log.
func (b *brain) served() []served {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]served(nil), b.log...)
}

func (b *brain) errors() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.errs...)
}

// roles returns the roles this brain served or released, by session.
func (b *brain) roles() map[string]string {
	out := map[string]string{}
	for _, s := range b.served() {
		out[s.Session] = s.Role
	}
	return out
}

// run polls brain_next until ctx ends, serving every claimable session of
// b.task in its own goroutine. Before the task is known it still polls (with
// no task filter), so the agent is attached when the task's first turn
// arrives, as plan §6.3 requires.
func (b *brain) run(ctx context.Context, roles ...string) {
	var wg sync.WaitGroup
	defer wg.Wait()
	for ctx.Err() == nil {
		args := map[string]any{"wait_s": 5}
		if tid := b.task.Load(); tid > 0 {
			args["task"] = tid
		}
		if len(roles) > 0 {
			args["roles"] = roles
		}
		r, err := b.call(ctx, "brain_next", args)
		if err != nil {
			if ctx.Err() == nil {
				b.fail("brain_next: %v", err)
				sleep(ctx, time.Second)
			}
			continue
		}
		if r.IsError {
			b.fail("brain_next refused")
			sleep(ctx, time.Second)
			continue
		}
		started := 0
		for _, p := range fakeagent.ParseNext(r.Text) {
			if tid := b.task.Load(); tid == 0 || p.Task != tid {
				continue
			}
			if b.claim != nil && !b.claim(p) {
				continue
			}
			b.mu.Lock()
			busy := b.active[p.Session]
			b.active[p.Session] = true
			b.mu.Unlock()
			if busy {
				continue
			}
			started++
			wg.Add(1)
			go func(p fakeagent.Pending) {
				defer wg.Done()
				defer func() {
					b.mu.Lock()
					delete(b.active, p.Session)
					b.mu.Unlock()
				}()
				b.serve(ctx, p)
			}(p)
		}
		if started == 0 && len(fakeagent.ParseNext(r.Text)) > 0 {
			sleep(ctx, 300*time.Millisecond) // listed sessions are not ours (yet)
		}
	}
}

// serve claims a session and plays the lab script until its conversation
// ends, it is cancelled, or the hook releases it.
func (b *brain) serve(ctx context.Context, p fakeagent.Pending) {
	r, err := b.call(ctx, "brain_claim", map[string]any{"session": p.Session})
	if err != nil || r.IsError {
		if ctx.Err() == nil && err != nil {
			b.fail("claim %s: %v", p.Session, err)
		}
		return // someone else took it, or it went upstream
	}
	lease, ok := fakeagent.ParseLease(r.Text)
	if !ok {
		b.fail("claim %s: no lease in the answer", p.Session)
		return
	}
	b.addView(p.Session, r.Text)
	for ctx.Err() == nil {
		hist, err := b.a.History(ctx, p.Session)
		if err != nil {
			if ctx.Err() == nil {
				b.fail("history %s: %v", p.Session, err)
			}
			return
		}
		if b.release != nil {
			to := b.release(turnInfo{Session: p.Session, Lease: lease, Role: p.Role, Task: p.Task, History: hist})
			if to == "hold" {
				b.record(served{Session: p.Session, Role: p.Role, Task: p.Task, Release: to})
				<-ctx.Done() // silent: no call renews the lease
				return
			}
			if to != "" {
				r, err := b.call(ctx, "brain_release", map[string]any{"session": p.Session, "lease": lease, "to": to})
				if err != nil || r.IsError {
					b.fail("release %s to %s failed", p.Session, to)
				}
				b.record(served{Session: p.Session, Role: p.Role, Task: p.Task, Release: to})
				return
			}
		}
		act := script.Next(p.Role, hist)
		calls, err := fakeagent.Calls(act)
		if err != nil {
			b.fail("script %s: %v", p.Session, err)
			return
		}
		args := map[string]any{"session": p.Session, "lease": lease, "wait_s": 30}
		if act.Text != "" {
			args["text"] = act.Text
		}
		if len(calls) > 0 {
			args["tool_calls"] = calls
		}
		res, err := b.call(ctx, "brain_reply", args)
		names := make([]string, len(calls))
		for i, c := range calls {
			names[i] = c.Name
		}
		// A reply whose wait for the next turn was cut by the end of the
		// test was delivered all the same.
		if (err == nil && !res.IsError) || (err != nil && ctx.Err() != nil) {
			b.record(served{Session: p.Session, Role: p.Role, Task: p.Task, Calls: names, Text: act.Text != ""})
		}
		if err != nil {
			if ctx.Err() == nil {
				b.fail("reply %s: %v", p.Session, err)
			}
			return
		}
	wait:
		for {
			o := fakeagent.ParseOutcome(res)
			switch o.Kind {
			case "delta":
				b.addView(p.Session, o.Text)
				break wait
			case "running":
				if o.Approval > 0 {
					b.mu.Lock()
					first := !b.seenAppr[o.Approval]
					b.seenAppr[o.Approval] = true
					b.running = append(b.running, o.Text)
					b.mu.Unlock()
					if first && b.onApproval != nil {
						b.onApproval(ctx, p.Task, o.Approval)
					}
				}
				res, err = b.call(ctx, "brain_wait", map[string]any{"session": p.Session, "lease": lease, "wait_s": 30})
				if err != nil {
					if ctx.Err() == nil {
						b.fail("wait %s: %v", p.Session, err)
					}
					return
				}
			case "ended":
				_, _ = b.call(ctx, "brain_release", map[string]any{"session": p.Session, "lease": lease, "to": "queue"})
				return
			case "cancelled":
				return
			default:
				if strings.HasPrefix(o.Text, "turn changed") {
					// ARTEX replaced the turn: see the new one, then answer it.
					res, err = b.call(ctx, "brain_wait", map[string]any{"session": p.Session, "lease": lease, "wait_s": 30})
					if err != nil {
						return
					}
					continue
				}
				b.fail("reply %s refused: %s", p.Session, o.Text)
				// Give the turn back rather than sit on the lease.
				_, _ = b.call(ctx, "brain_release", map[string]any{"session": p.Session, "lease": lease, "to": "queue"})
				return
			}
		}
	}
}

// createTask calls artex_task_create and returns the new task's id.
func (b *brain) createTask(ctx context.Context, args map[string]any) (int64, error) {
	r, err := b.call(ctx, "artex_task_create", args)
	if err != nil {
		return 0, err
	}
	if r.IsError {
		return 0, &toolError{text: r.Text}
	}
	m := createdRE.FindStringSubmatch(r.Text)
	if m == nil {
		return 0, fmt.Errorf("artex_task_create: no task id in %q", clip(r.Text, 120))
	}
	return strconv.ParseInt(m[1], 10, 64)
}

var createdRE = regexp.MustCompile(`created task #(\d+)`)

// toolError is an MCP tool's error result.
type toolError struct{ text string }

func (e *toolError) Error() string { return e.text }

// route calls brain_route.
func (b *brain) route(ctx context.Context, task int64, routes map[string]string, onAbsent string) error {
	args := map[string]any{"task": task}
	if len(routes) > 0 {
		args["routes"] = routes
	}
	if onAbsent != "" {
		args["on_absent"] = onAbsent
	}
	r, err := b.call(ctx, "brain_route", args)
	if err != nil {
		return err
	}
	if r.IsError {
		return &toolError{text: r.Text}
	}
	return nil
}

// tool calls an MCP tool and returns its text, or its error text as an error.
func (b *brain) tool(ctx context.Context, name string, args map[string]any) (string, error) {
	r, err := b.call(ctx, name, args)
	if err != nil {
		return "", err
	}
	if r.IsError {
		return "", &toolError{text: r.Text}
	}
	return r.Text, nil
}

func sleep(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}
