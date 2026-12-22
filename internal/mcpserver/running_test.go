package mcpserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"artex-mcp/internal/artexapi"
	"artex-mcp/internal/broker"
	"artex-mcp/internal/config"
	"artex-mcp/internal/core"
	"artex-mcp/internal/oai"
	"artex-mcp/internal/session"
	"artex-mcp/test/fakeagent"
	"artex-mcp/test/fakes"
)

// runningArtex is an ARTEX with one task (1, exploration 101) whose run state
// the test sets.
type runningArtex struct {
	mu       sync.Mutex
	down     bool
	task     map[string]any // merged into the task
	intents  map[int]string // intent id → state
	model    string         // what every role resolves to
	approval bool
}

func (f *runningArtex) set(change func(*runningArtex)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change(f)
}

func (f *runningArtex) handler() http.Handler {
	mux := http.NewServeMux()
	handle := func(route string, answer func() any) {
		mux.HandleFunc(route, func(w http.ResponseWriter, _ *http.Request) {
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.down {
				http.Error(w, "down", http.StatusInternalServerError)
				return
			}
			writeJSON(w, answer())
		})
	}
	task := func() map[string]any {
		t := taskJSON(1, 101, "Alpha")
		for k, v := range f.task {
			t[k] = v
		}
		return t
	}
	mux.HandleFunc("POST /api/auth/login", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, map[string]any{"token": "tok"}) })
	mux.HandleFunc("GET /api/me", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]any{"expires_at": time.Now().Add(24 * time.Hour).UTC()})
	})
	mux.HandleFunc("POST /api/auth/logout", func(http.ResponseWriter, *http.Request) {})
	mux.HandleFunc("GET /api/tasks", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]any{"tasks": []any{taskJSON(1, 101, "Alpha")}, "active": 0})
	})
	handle("GET /api/tasks/{id}", func() any { return task() })
	handle("GET /api/tasks/{id}/llm/resolution", func() any {
		r := map[string]any{"name": "Some profile", "model": f.model, "source": "task_chain", "available": true}
		return map[string]any{"planner": r, "worker": r, "mainagent": r}
	})
	handle("GET /api/exploration/nodes", func() any {
		items := []any{}
		for id, st := range f.intents {
			items = append(items, map[string]any{"id": id, "type": "intent", "state": st, "payload": "{}"})
		}
		return map[string]any{"items": items, "total": len(items), "page": 1, "size": 200}
	})
	handle("GET /api/intercept/task/{id}", func() any {
		items := []any{}
		if f.approval {
			items = append(items, map[string]any{"id": 9, "status": "pending", "tool_name": "Bash", "tool_input": map[string]any{}})
		}
		return map[string]any{"items": items, "total": len(items), "page": 1, "page_size": 20}
	})
	return mux
}

// serving is an MCP client that holds one session of task 1 and has answered
// its first turn with a tool call.
type serving struct {
	artex   *runningArtex
	b       *broker.Broker
	rec     *ctxRecorder
	a       *fakeagent.Agent
	clk     *testClock
	session string
	lease   string
	pend    *broker.Pending
}

type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *testClock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *testClock) Add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// ctxRecorder refuses a write whose context has ended, as database/sql does.
type ctxRecorder struct{ fakes.Recorder }

func (r *ctxRecorder) RecordAction(ctx context.Context, a core.ActionRecord) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return r.Recorder.RecordAction(ctx, a)
}

func (r *ctxRecorder) of(op string) (out []core.ActionRecord) {
	r.Lock()
	defer r.Unlock()
	for _, a := range r.Actions {
		if a.Operation == op {
			out = append(out, a)
		}
	}
	return out
}

func claimedSession(t *testing.T, sess string) *serving {
	t.Helper()
	sv := &serving{session: sess, rec: &ctxRecorder{}, clk: &testClock{t: time.Unix(1_800_000_000, 0)},
		artex: &runningArtex{model: "agent:codex", intents: map[int]string{5: "running"}}}
	ts := httptest.NewServer(sv.artex.handler())
	t.Cleanup(ts.Close)
	api, err := artexapi.New(artexapi.Options{BaseURL: ts.URL, Username: "svc", Password: config.NewSecret("pw")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { api.Close(context.Background()) })
	rig := newRigWith(t, func(d *Deps) {
		sv.b = broker.New(d.Access, api, fakes.NewRouteStore(), nil, broker.Options{Now: sv.clk.Now, JanitorInterval: time.Hour})
		t.Cleanup(sv.b.Close)
		d.API, d.Resolver, d.Profiles, d.Broker, d.Recorder = api, api, api, sv.b, sv.rec
	})
	sv.a = rig.connect(t, "tok-codex")
	sv.pend = sv.turn(t, "first")
	res := sv.call(t, "brain_claim", map[string]any{"session": sess})
	id, ok := strings.CutPrefix(res, "LEASE ")
	if !ok {
		t.Fatalf("claim: %s", res)
	}
	sv.lease, _, _ = strings.Cut(id, " ")
	return sv
}

func runningSession(t *testing.T, sess string) *serving {
	t.Helper()
	sv := claimedSession(t, sess)
	if got := sv.reply(t); !strings.HasPrefix(got, "running") {
		t.Fatalf("brain_reply: %s", got)
	}
	return sv
}

func (sv *serving) turn(t *testing.T, content string) *broker.Pending {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"model": "agent", "stream": true,
		"messages": []any{map[string]any{"role": "user", "content": content}},
		"tools": []any{map[string]any{"type": "function", "function": map[string]any{
			"name": "Bash", "parameters": map[string]any{"type": "object"}}}}})
	req, err := oai.DecodeRequest(body)
	if err != nil {
		t.Fatal(err)
	}
	return sv.b.Register(broker.RegisterReq{Session: session.Parse(sv.session), TaskID: 1, Route: "agent", OnAbsent: "wait", Request: req, ReqHash: content})
}

func (sv *serving) call(t *testing.T, tool string, args map[string]any) string {
	t.Helper()
	res, err := sv.a.Call(t.Context(), tool, args)
	if err != nil {
		t.Fatalf("%s: %v", tool, err)
	}
	return res.Text
}

func (sv *serving) wait(t *testing.T) string {
	t.Helper()
	return sv.call(t, "brain_wait", map[string]any{"session": sv.session, "lease": sv.lease, "wait_s": 0})
}

func (sv *serving) replyArgs(waitS int) map[string]any {
	return map[string]any{"session": sv.session, "lease": sv.lease, "wait_s": waitS,
		"tool_calls": []any{map[string]any{"name": "Bash", "arguments": map[string]any{}}}}
}

func (sv *serving) reply(t *testing.T) string {
	t.Helper()
	return sv.call(t, "brain_reply", sv.replyArgs(0))
}

// brain_wait before the reply says it is the agent's turn and shows it again.
func TestWaitBeforeReplySaysYourTurn(t *testing.T) {
	sv := claimedSession(t, "exp101-worker-i5")
	got := sv.wait(t)
	if !strings.HasPrefix(got, "YOUR TURN") || !strings.Contains(got, "first") || strings.Contains(got, "running:") {
		t.Fatalf("brain_wait on the agent's own turn:\n%s", got)
	}
}

// An agent whose tool call runs is told when no turn can follow any more: the
// task or intent is over or paused, or the role goes elsewhere now. It used to
// hear "running" for ever and keep polling.
func TestWaitSaysWhenNoTurnCanFollow(t *testing.T) {
	const worker, planner, mainAgent = "exp101-worker-i5", "exp101-planner", "exp101-main"
	for _, tc := range []struct {
		name, session string
		change        func(*runningArtex)
		want          string // "" = plain running
	}{
		{"nothing changed", worker, func(*runningArtex) {}, ""},
		{"ARTEX cannot be read", worker, func(f *runningArtex) { f.down = true }, ""},
		{"task done", worker, func(f *runningArtex) { f.task = map[string]any{"status": "done"} }, "ended: task 1 is done"},
		{"task timed out", planner, func(f *runningArtex) { f.task = map[string]any{"status": "timeout"} }, "ended: task 1 is timeout"},
		{"task paused", planner, func(f *runningArtex) { f.task = map[string]any{"paused": true} }, "ended: task 1 is paused"},
		{"intent stopped", worker, func(f *runningArtex) { f.intents[5] = "stopped" }, "ended: intent 5 is stopped"},
		{"another intent stopped", worker, func(f *runningArtex) { f.intents[6] = "stopped" }, ""},
		{"intent list without it", worker, func(f *runningArtex) { f.intents = nil }, ""},
		{"moved to another provider", worker, func(f *runningArtex) { f.model = "deepseek-chat" }, "past artex-mcp"},
		{"moved to the upstream profile", worker, func(f *runningArtex) { f.model = "upstream" }, "goes to the upstream provider"},
		{"moved to another agent", planner, func(f *runningArtex) { f.model = "agent:hermes" }, "goes to agent hermes"},
		{"planner waiting", planner, func(f *runningArtex) {
			f.task = map[string]any{"planning": map[string]any{"state": "waiting"}}
		}, "planner is waiting"},
		// A human can chat with the main agent of a finished task.
		{"main agent on a finished task", mainAgent, func(f *runningArtex) { f.task = map[string]any{"status": "done"} }, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sv := runningSession(t, tc.session)
			sv.artex.set(tc.change)
			sv.clk.Add(20 * time.Second)
			got := sv.wait(t)
			if tc.want == "" {
				if !strings.HasPrefix(got, "running") || strings.Contains(got, "note:") {
					t.Fatalf("got:\n%s\nwant plain running", got)
				}
				if !strings.Contains(got, "no new turn for 20s") {
					t.Errorf("the elapsed time is missing:\n%s", got)
				}
				return
			}
			if !strings.Contains(got, tc.want) {
				t.Fatalf("got:\n%s\nwant %q", got, tc.want)
			}
		})
	}
}

// A pending approval still shows, and other waiting sessions are announced.
func TestRunningShowsApprovalAndWaitingSessions(t *testing.T) {
	sv := runningSession(t, "exp101-worker-i5")
	sv.artex.set(func(f *runningArtex) { f.approval = true })
	other := *sv
	other.session = "exp101-worker-i6"
	other.turn(t, "other work")
	sv.clk.Add(20 * time.Second)
	got := sv.wait(t)
	for _, want := range []string{"approval #9", "ALSO WAITING: 1 other session"} {
		if !strings.Contains(got, want) {
			t.Errorf("%q is missing:\n%s", want, got)
		}
	}
}

// "cancelled" sends the agent back to brain_next, says so again when asked
// again, and the lease that is over can still be released, as older
// instructions tell agents to do.
func TestCancelledEndsTheLease(t *testing.T) {
	sv := runningSession(t, "exp101-worker-i5")
	sv.b.NoteUpstream(sv.session)
	for range 2 {
		if got := sv.wait(t); !strings.HasPrefix(got, "cancelled: this session's turns now go to the upstream") || !strings.Contains(got, "brain_next") {
			t.Fatalf("brain_wait: %s", got)
		}
	}
	if got := sv.call(t, "brain_release", map[string]any{"session": sv.session, "lease": sv.lease, "to": "queue"}); !strings.HasPrefix(got, "released") {
		t.Errorf("brain_release: %s", got)
	}
}

// A reply that reached ARTEX is audited even when the client hangs up during
// the wait that follows it. It used to leave no trace.
func TestDeliveredReplyIsAuditedWhenTheClientLeaves(t *testing.T) {
	sv := claimedSession(t, "exp101-worker-i5")
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	if _, err := sv.a.Call(ctx, "brain_reply", sv.replyArgs(30)); err == nil {
		t.Fatal("the call returned; the test needs it cut")
	}
	select {
	case sig := <-sv.pend.Signals():
		if sig.Kind != broker.SigReply {
			t.Fatalf("signal %+v", sig)
		}
	default:
		t.Fatal("the reply did not reach the model port")
	}
	rows := sv.rec.of("brain_reply")
	if len(rows) != 1 || rows[0].Decision != decAllow || rows[0].Outcome != outOK || rows[0].TaskID != 1 {
		t.Fatalf("audit rows of the delivered reply: %+v, want one allow/ok on task 1", rows)
	}
}

// A reply to a turn that is gone is not audited as delivered.
func TestReplyToAGoneTurnIsNotAuditedAsDelivered(t *testing.T) {
	sv := claimedSession(t, "exp101-worker-i5")
	sv.b.NoteUpstream(sv.session)
	if got := sv.reply(t); !strings.HasPrefix(got, "cancelled") || !strings.Contains(got, "brain_next") {
		t.Fatalf("brain_reply: %s", got)
	}
	if rows := sv.rec.of("brain_reply"); len(rows) != 1 || rows[0].Outcome == outOK {
		t.Fatalf("audit rows: %+v, want one that does not say ok", rows)
	}
}
