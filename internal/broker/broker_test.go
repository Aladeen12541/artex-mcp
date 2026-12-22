package broker_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"artex-mcp/internal/broker"
	"artex-mcp/internal/core"
	"artex-mcp/internal/oai"
	"artex-mcp/internal/session"
	"artex-mcp/test/fakes"
)

type harness struct {
	b     *broker.Broker
	acc   *fakes.Access
	store *fakes.RouteStore
	rec   *fakes.Recorder
	p     core.Principal
	ctx   context.Context
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	acc := fakes.NewAccess()
	p := core.Principal{ID: "p_cc", Label: "claude-code", CreateTasks: true}
	acc.AddPrincipal(p, "tok")
	acc.Grant(p.ID, 12, core.GrantSession, core.GrantReview, core.GrantOperator)
	store := fakes.NewRouteStore()
	rec := fakes.NewRecorder()
	b := broker.New(acc, fakes.NewResolver(), store, rec, broker.Options{
		AttachWindow:    5 * time.Second,
		AttachTimeout:   300 * time.Millisecond,
		OrphanGrace:     40 * time.Millisecond,
		LeaseTTL:        300 * time.Millisecond,
		JanitorInterval: 10 * time.Millisecond,
		EndedGrace:      40 * time.Millisecond,
		HeaderDeadline:  time.Second,
	})
	t.Cleanup(b.Close)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	return &harness{b: b, acc: acc, store: store, rec: rec, p: p, ctx: ctx}
}

func (h *harness) rr(sess, route, onAbsent string, req *oai.Request) broker.RegisterReq {
	return broker.RegisterReq{
		Session: session.Parse(sess), TaskID: 12, Route: route,
		OnAbsent: onAbsent, Request: req, ReqHash: bodyHash(req.Raw()),
	}
}

func bodyHash(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

func req(t *testing.T, msgs ...oai.Message) *oai.Request {
	t.Helper()
	return mustReq(msgs...)
}

// mustReq builds a request and panics on error, so it is safe to call from a
// goroutine (where t.Fatal is not allowed).
func mustReq(msgs ...oai.Message) *oai.Request {
	body, err := json.Marshal(map[string]any{
		"model": "agent:claude-code", "messages": msgs, "stream": true,
		"tools": []oai.Tool{{Type: "function", Function: oai.ToolFunc{Name: "Bash", Parameters: map[string]any{"type": "object"}}}},
	})
	if err != nil {
		panic(err)
	}
	r, err := oai.DecodeRequest(body)
	if err != nil {
		panic(err)
	}
	return r
}

func msg(role, content string) oai.Message {
	return oai.Message{Role: role, Content: json.RawMessage(strconv.Quote(content))}
}
func asstCall(id string) oai.Message {
	return oai.Message{Role: "assistant", ToolCalls: []oai.ToolCall{{ID: id, Type: "function", Function: oai.ToolCallFunc{Name: "Bash", Arguments: "{}"}}}}
}
func toolRes(id, content string) oai.Message {
	return oai.Message{Role: "tool", ToolCallID: id, Content: json.RawMessage(strconv.Quote(content))}
}

// runModelPort emulates the model port: register, await claim (reporting the
// disposition at once), then read one signal if the turn streams.
func (h *harness) runModelPort(rr broker.RegisterReq) (*broker.Pending, <-chan broker.Disposition, <-chan broker.Signal) {
	pend := h.b.Register(rr)
	dispCh := make(chan broker.Disposition, 1)
	sigCh := make(chan broker.Signal, 1)
	go func() {
		d := pend.AwaitClaim(h.ctx)
		dispCh <- d
		if d != broker.DispStream {
			return
		}
		select {
		case sig := <-pend.Signals():
			sigCh <- sig
		case <-h.ctx.Done():
		}
	}()
	return pend, dispCh, sigCh
}

func (h *harness) attach() { _, _ = h.b.Next(h.ctx, h.p, broker.Filter{}, 0) }

func (h *harness) claimFirst(t *testing.T) (sess, lease string) {
	t.Helper()
	sums, err := h.b.Next(h.ctx, h.p, broker.Filter{}, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if len(sums) == 0 {
		t.Fatal("no claimable session")
	}
	lease, _, _, err = h.b.Claim(h.ctx, h.p, sums[0].Session)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	return sums[0].Session, lease
}

func TestHappyMultiTurn(t *testing.T) {
	h := newHarness(t)
	h.attach()
	const sess = "exp12-worker-i41"
	const route = "agent:claude-code"
	req1 := mustReq(msg("system", "you are a worker"), msg("user", "enumerate"))
	pend1 := h.b.Register(h.rr(sess, route, "fail", req1))

	claimed := make(chan broker.Disposition, 1)
	sigs := make(chan broker.Signal, 2)
	// One model-port goroutine owns pend1.Signals(), then registers turn 2.
	go func() {
		d1 := pend1.AwaitClaim(h.ctx)
		claimed <- d1
		if d1 != broker.DispStream {
			return
		}
		sig1 := <-pend1.Signals()
		sigs <- sig1
		id := sig1.Reply.ToolCalls[0].ID
		req2 := mustReq(msg("system", "you are a worker"), msg("user", "enumerate"),
			asstCall(id), toolRes(id, "port 80 open"), msg("user", "keep going"))
		pend2 := h.b.Register(h.rr(sess, route, "fail", req2))
		if pend2.AwaitClaim(h.ctx) != broker.DispStream {
			return
		}
		sigs <- <-pend2.Signals()
	}()

	sessID, lease := h.claimFirst(t)
	if d := <-claimed; d != broker.DispStream {
		t.Fatalf("turn1 disposition = %v", d)
	}

	wr1, err := h.b.Reply(h.ctx, h.p, sessID, lease,
		broker.Reply{Text: "running", ToolCalls: []broker.ToolCall{{Name: "Bash", Arguments: `{}`}}}, time.Second)
	if err != nil {
		t.Fatalf("reply turn1: %v", err)
	}
	if wr1.Kind != "delta" {
		t.Fatalf("turn1 reply should yield the turn2 delta, got %q", wr1.Kind)
	}
	if !strings.Contains(wr1.Text, "port 80 open") {
		t.Errorf("turn2 delta should contain the tool result verbatim, got: %s", wr1.Text)
	}

	sig1 := <-sigs
	if sig1.Kind != broker.SigReply {
		t.Fatal("turn1 reply was not streamed to the model port")
	}
	if len(sig1.Reply.ToolCalls) != 1 || !strings.HasPrefix(sig1.Reply.ToolCalls[0].ID, "call_") {
		t.Errorf("tool call id should be assigned as call_*, got %+v", sig1.Reply.ToolCalls)
	}

	wr2, err := h.b.Reply(h.ctx, h.p, sessID, lease, broker.Reply{Text: "done"}, 200*time.Millisecond)
	if err != nil {
		t.Fatalf("reply turn2: %v", err)
	}
	if wr2.Kind != "ended" {
		t.Errorf("text-only reply with no follow-up should end, got %q", wr2.Kind)
	}
	if sig2 := <-sigs; sig2.Kind != broker.SigReply || sig2.Reply.Text != "done" {
		t.Errorf("turn2 reply not streamed correctly: %+v", sig2)
	}
}

func TestOnAbsentFailNoAttach(t *testing.T) {
	h := newHarness(t)
	_, disp, _ := h.runModelPort(h.rr("exp12-planner", "agent:claude-code", "fail", req(t, msg("user", "x"))))
	if d := <-disp; d != broker.DispFail {
		t.Fatalf("no attach + on_absent=fail should give DispFail, got %v", d)
	}
}

func TestOnAbsentUpstreamNoAttach(t *testing.T) {
	h := newHarness(t)
	_, disp, _ := h.runModelPort(h.rr("exp12-planner", "agent:claude-code", "upstream", req(t, msg("user", "x"))))
	if d := <-disp; d != broker.DispUpstream {
		t.Fatalf("no attach + on_absent=upstream should give DispUpstream, got %v", d)
	}
}

func TestAttachedTimeoutUpstream(t *testing.T) {
	h := newHarness(t)
	h.attach() // attached, but nobody will claim
	start := time.Now()
	_, disp, _ := h.runModelPort(h.rr("exp12-planner", "agent:claude-code", "upstream", req(t, msg("user", "x"))))
	if d := <-disp; d != broker.DispUpstream {
		t.Fatalf("attached but unclaimed should hit attach_timeout then upstream, got %v", d)
	}
	if time.Since(start) < 150*time.Millisecond {
		t.Error("should have waited roughly attach_timeout before applying on_absent")
	}
}

func TestLeaseExpiryRequeues(t *testing.T) {
	h := newHarness(t)
	h.attach()
	_, disp, _ := h.runModelPort(h.rr("exp12-worker-i41", "agent:claude-code", "fail", req(t, msg("user", "x"))))
	sess, _ := h.claimFirst(t)
	if d := <-disp; d != broker.DispStream {
		t.Fatalf("disp = %v", d)
	}
	// Do not refresh the lease; the janitor must requeue the turn.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		sums, _ := h.b.Next(h.ctx, h.p, broker.Filter{}, 50*time.Millisecond)
		for _, s := range sums {
			if s.Session == sess {
				return // requeued and claimable again
			}
		}
	}
	t.Fatal("expired lease did not return the turn to the queue")
}

func TestDedupRebinds(t *testing.T) {
	h := newHarness(t)
	h.attach()
	r := req(t, msg("user", "x"))
	pend1 := h.b.Register(h.rr("exp12-worker-i41", "agent:claude-code", "fail", r))
	// Identical retry.
	pend2 := h.b.Register(h.rr("exp12-worker-i41", "agent:claude-code", "fail", r))
	if pend1.Seq() != pend2.Seq() {
		t.Errorf("identical request should rebind to the same turn: %d vs %d", pend1.Seq(), pend2.Seq())
	}
}

func TestOrphanThenCancel(t *testing.T) {
	h := newHarness(t)
	h.attach()
	reqCtx, cancel := context.WithCancel(context.Background())
	pend := h.b.Register(h.rr("exp12-worker-i41", "agent:claude-code", "fail", req(t, msg("user", "x"))))
	// Emulate the model port: after commit, orphan the turn when ARTEX's context
	// is cancelled.
	go func() {
		if pend.AwaitClaim(reqCtx) == broker.DispStream {
			select {
			case <-pend.Signals():
			case <-reqCtx.Done():
				pend.Orphan()
			}
		}
	}()
	sess, lease := h.claimFirst(t)
	// ARTEX disconnects.
	cancel()
	// Within the orphan grace + janitor, the turn becomes cancelled; a wait
	// reports it. Until the disconnect is noticed it returns the turn itself.
	wr, err := h.b.Wait(h.ctx, h.p, sess, lease, time.Second)
	for i := 0; i < 100 && err == nil && wr.Repeat; i++ {
		time.Sleep(5 * time.Millisecond)
		wr, err = h.b.Wait(h.ctx, h.p, sess, lease, time.Second)
	}
	if err != nil {
		t.Fatalf("wait: %v", err)
	}
	if wr.Kind != "cancelled" {
		t.Fatalf("after ARTEX cancel the turn should be cancelled, got %q", wr.Kind)
	}
}

func TestEmptyReplyRefused(t *testing.T) {
	h := newHarness(t)
	h.attach()
	_, disp, _ := h.runModelPort(h.rr("exp12-worker-i41", "agent:claude-code", "fail", req(t, msg("user", "x"))))
	sess, lease := h.claimFirst(t)
	<-disp
	_, err := h.b.Reply(h.ctx, h.p, sess, lease, broker.Reply{}, 50*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "empty reply") {
		t.Fatalf("empty reply should be refused, got %v", err)
	}
}

func TestInvalidToolCallKeepsTurnOpen(t *testing.T) {
	h := newHarness(t)
	h.attach()
	_, disp, _ := h.runModelPort(h.rr("exp12-worker-i41", "agent:claude-code", "fail", req(t, msg("user", "x"))))
	sess, lease := h.claimFirst(t)
	<-disp
	_, err := h.b.Reply(h.ctx, h.p, sess, lease, broker.Reply{ToolCalls: []broker.ToolCall{{Name: "NotOffered", Arguments: "{}"}}}, 50*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "not offered") {
		t.Fatalf("want not-offered error, got %v", err)
	}
	// Turn still open: a valid reply now succeeds.
	if _, err := h.b.Reply(h.ctx, h.p, sess, lease, broker.Reply{Text: "ok"}, 50*time.Millisecond); err != nil {
		t.Fatalf("turn should remain open after an invalid reply: %v", err)
	}
}

func TestAccessDenied(t *testing.T) {
	h := newHarness(t)
	h.attach()
	h.b.Register(h.rr("exp12-worker-i41", "agent:claude-code", "fail", req(t, msg("user", "x"))))
	// A different principal without the session grant cannot claim.
	other := core.Principal{ID: "p_other", Label: "other"}
	h.acc.AddPrincipal(other, "tok2")
	sums, _ := h.b.Next(h.ctx, other, broker.Filter{}, 200*time.Millisecond)
	if len(sums) != 0 {
		t.Fatal("principal without session grant must not see the session")
	}
	// Even if it learns the session id, Claim is denied.
	if _, _, _, err := h.b.Claim(h.ctx, other, "exp12-worker-i41"); err == nil {
		t.Fatal("claim must be denied without the session grant")
	}
}

func TestLabelMismatchDenied(t *testing.T) {
	h := newHarness(t)
	// Another labelled principal WITH a session grant but the wrong label.
	other := core.Principal{ID: "p_codex", Label: "codex"}
	h.acc.AddPrincipal(other, "tok3")
	h.acc.Grant(other.ID, 12, core.GrantSession)
	h.attach()
	h.b.Register(h.rr("exp12-worker-i41", "agent:claude-code", "fail", req(t, msg("user", "x"))))
	if _, _, _, err := h.b.Claim(h.ctx, other, "exp12-worker-i41"); err == nil {
		t.Fatal("an agent:<label> session must reject a differently-labelled principal")
	}
}

func TestReleaseToQueue(t *testing.T) {
	h := newHarness(t)
	h.attach()
	_, disp, _ := h.runModelPort(h.rr("exp12-worker-i41", "agent:claude-code", "fail", req(t, msg("user", "x"))))
	sess, lease := h.claimFirst(t)
	<-disp
	if err := h.b.Release(h.ctx, h.p, sess, lease, "queue"); err != nil {
		t.Fatalf("release: %v", err)
	}
	sums, _ := h.b.Next(h.ctx, h.p, broker.Filter{}, time.Second)
	found := false
	for _, s := range sums {
		if s.Session == sess {
			found = true
		}
	}
	if !found {
		t.Error("released-to-queue session should be claimable again")
	}
}

func TestSetRoutePersists(t *testing.T) {
	h := newHarness(t)
	eff, err := h.b.SetRoute(h.ctx, h.p, 12, map[core.Role]string{core.RolePlanner: "agent:claude-code"}, "upstream")
	if err != nil {
		t.Fatalf("SetRoute: %v", err)
	}
	if eff[core.RolePlanner] != "agent:claude-code" {
		t.Errorf("effective route = %v", eff)
	}
	if h.store.Count() == 0 {
		t.Error("route override was not persisted to the store")
	}
	route, onAbsent, ok := h.b.RouteFor(12, core.RolePlanner)
	if !ok || route != "agent:claude-code" || onAbsent != "upstream" {
		t.Errorf("RouteFor = (%q,%q,%v)", route, onAbsent, ok)
	}
	// default removes the override.
	if _, err := h.b.SetRoute(h.ctx, h.p, 12, map[core.Role]string{core.RolePlanner: "default"}, ""); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := h.b.RouteFor(12, core.RolePlanner); ok {
		if r, _, _ := h.b.RouteFor(12, core.RolePlanner); r != "" {
			t.Error("default should remove the role override")
		}
	}
}

func TestSetRouteRequiresOperator(t *testing.T) {
	h := newHarness(t)
	noOp := core.Principal{ID: "p_noop", Label: "noop"}
	h.acc.AddPrincipal(noOp, "tok4")
	h.acc.Grant(noOp.ID, 12, core.GrantSession) // session but not operator
	if _, err := h.b.SetRoute(h.ctx, noOp, 12, map[core.Role]string{core.RolePlanner: "upstream"}, ""); err == nil {
		t.Fatal("SetRoute must require the operator grant")
	}
}
