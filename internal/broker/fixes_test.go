package broker_test

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"artex-mcp/internal/broker"
	"artex-mcp/internal/core"
	"artex-mcp/internal/oai"
	"artex-mcp/test/fakes"
)

// fakeClock is a goroutine-safe settable clock for Options.Now.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// clockedBroker is a broker on a fake clock whose janitor never runs, so lease
// expiry happens only through the calls under test.
func clockedBroker(t *testing.T, ttl time.Duration) (*broker.Broker, *fakeClock, core.Principal) {
	t.Helper()
	clk := &fakeClock{t: time.Unix(1_800_000_000, 0)}
	acc := fakes.NewAccess()
	p := core.Principal{ID: "p_cc", Label: "claude-code"}
	acc.AddPrincipal(p, "tok")
	acc.Grant(p.ID, 12, core.GrantSession, core.GrantReview)
	b := broker.New(acc, fakes.NewResolver(), fakes.NewRouteStore(), fakes.NewRecorder(), broker.Options{
		LeaseTTL: ttl, JanitorInterval: time.Hour, AttachWindow: time.Hour, AttachTimeout: time.Hour, Now: clk.Now,
	})
	t.Cleanup(b.Close)
	return b, clk, p
}

// Every call of the lease holder renews the lease: repeated waits across three
// TTLs keep it, and so do brain_read, brain_tool_schema and brain_reply;
// silence longer than the TTL loses it.
func TestEveryHolderCallRenewsLease(t *testing.T) {
	const ttl = time.Minute
	b, clk, p := clockedBroker(t, ttl)
	ctx := context.Background()
	const sess = "exp12-worker-i41"
	h := &harness{b: b, p: p, ctx: ctx}
	b.Register(h.rr(sess, "agent:claude-code", "wait", mustReq(msg("user", "enumerate"))))
	lease, _, _, err := b.Claim(ctx, p, sess)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if wr, err := b.Reply(ctx, p, sess, lease, broker.Reply{ToolCalls: []broker.ToolCall{{Name: "Bash", Arguments: `{}`}}}, 0); err != nil || wr.Kind != "running" {
		t.Fatalf("reply = %+v, %v; want running", wr, err)
	}
	for i := 0; i < 6; i++ { // 6 × TTL/2 = 3 × TTL
		clk.Add(ttl / 2)
		if wr, err := b.Wait(ctx, p, sess, lease, 0); err != nil || wr.Kind != "running" {
			t.Fatalf("wait %d at +%s: %+v, %v; want running with the lease kept", i, time.Duration(i+1)*ttl/2, wr, err)
		}
	}
	clk.Add(ttl * 3 / 4)
	if _, err := b.Read(p, sess, "history", 0, 0, 0); err != nil {
		t.Fatalf("read: %v", err)
	}
	clk.Add(ttl * 3 / 4)
	if _, err := b.ToolSchema(p, sess, []string{"Bash"}); err != nil {
		t.Fatalf("tool schema: %v", err)
	}
	clk.Add(ttl * 3 / 4)
	if _, err := b.Wait(ctx, p, sess, lease, 0); err != nil {
		t.Fatalf("brain_read and brain_tool_schema should have renewed the lease: %v", err)
	}

	// brain_reply renews too: a new turn arrives (claimed at once for the
	// holder), the holder sees it and answers it late but within a TTL.
	b.Register(h.rr(sess, "agent:claude-code", "wait", mustReq(msg("user", "enumerate"), asstCall("call_x"), toolRes("call_x", "80 open"))))
	if wr, err := b.Wait(ctx, p, sess, lease, 0); err != nil || wr.Kind != "delta" {
		t.Fatalf("wait for turn 2 = %+v, %v", wr, err)
	}
	clk.Add(ttl * 3 / 4)
	if _, err := b.Reply(ctx, p, sess, lease, broker.Reply{ToolCalls: []broker.ToolCall{{Name: "Bash", Arguments: `{}`}}}, 0); err != nil {
		t.Fatalf("reply within the TTL: %v", err)
	}
	clk.Add(ttl * 3 / 4)
	if _, err := b.Wait(ctx, p, sess, lease, 0); err != nil {
		t.Fatalf("brain_reply should have renewed the lease: %v", err)
	}

	// Silence longer than the TTL loses the lease.
	clk.Add(ttl + time.Second)
	if _, err := b.Wait(ctx, p, sess, lease, 0); err == nil || !strings.Contains(err.Error(), "lease expired") {
		t.Fatalf("after %s of silence the lease should be gone, got %v", ttl+time.Second, err)
	}
}

// A lease does not expire while its holder waits in brain_wait, even when the
// wait outlasts the TTL.
func TestLeaseHeldDuringWait(t *testing.T) {
	h := newHarness(t) // LeaseTTL 300ms, janitor every 10ms
	h.attach()
	const sess = "exp12-worker-i41"
	h.b.Register(h.rr(sess, "agent:claude-code", "wait", mustReq(msg("user", "x"))))
	lease, _, _, err := h.b.Claim(h.ctx, h.p, sess)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.b.Reply(h.ctx, h.p, sess, lease, broker.Reply{ToolCalls: []broker.ToolCall{{Name: "Bash", Arguments: `{}`}}}, 0); err != nil {
		t.Fatal(err)
	}
	if wr, err := h.b.Wait(h.ctx, h.p, sess, lease, 700*time.Millisecond); err != nil || wr.Kind != "running" {
		t.Fatalf("a wait longer than the TTL = %+v, %v; want running", wr, err)
	}
	if _, err := h.b.Wait(h.ctx, h.p, sess, lease, 0); err != nil {
		t.Fatalf("the lease should survive the holder's own long wait: %v", err)
	}
}

// A reply is bound to the turn its author last saw: when ARTEX replaces the
// pending turn, the reply is refused and nothing is delivered; after
// brain_wait (or brain_read) shows the new turn, the reply goes through.
func TestReplyBoundToSeenTurn(t *testing.T) {
	for _, via := range []string{"wait", "read"} {
		t.Run(via, func(t *testing.T) {
			h := newHarness(t)
			h.attach()
			const sess = "exp12-worker-i41"
			route := "agent:claude-code"
			h.b.Register(h.rr(sess, route, "wait", mustReq(msg("user", "first question"))))
			lease, _, _, err := h.b.Claim(h.ctx, h.p, sess)
			if err != nil {
				t.Fatal(err)
			}
			// ARTEX replaces the turn (a different request supersedes it).
			pend2 := h.b.Register(h.rr(sess, route, "wait", mustReq(msg("user", "second question"))))
			_, err = h.b.Reply(h.ctx, h.p, sess, lease, broker.Reply{Text: "answer to the first"}, 0)
			if err == nil || !strings.Contains(err.Error(), "turn changed") || !strings.Contains(err.Error(), "brain_wait or brain_read") {
				t.Fatalf("a reply to a replaced turn should be refused naming brain_wait/brain_read, got %v", err)
			}
			if strings.Contains(err.Error(), "\n") {
				t.Errorf("the refusal must be one line: %q", err)
			}
			select {
			case sig := <-pend2.Signals():
				t.Fatalf("nothing may reach ARTEX after a refused reply, got %+v", sig)
			default:
			}
			switch via {
			case "wait":
				wr, err := h.b.Wait(h.ctx, h.p, sess, lease, 100*time.Millisecond)
				if err != nil || wr.Kind != "delta" || !strings.Contains(wr.Text, "second question") {
					t.Fatalf("brain_wait should show the new turn: %+v, %v", wr, err)
				}
			case "read":
				page, err := h.b.Read(h.p, sess, "history", 0, 0, 0)
				if err != nil || !strings.Contains(page, "second question") {
					t.Fatalf("brain_read should show the new turn: %q, %v", page, err)
				}
			}
			if _, err := h.b.Reply(h.ctx, h.p, sess, lease, broker.Reply{Text: "answer to the second"}, 0); err != nil {
				t.Fatalf("after seeing the new turn the reply should go through: %v", err)
			}
			select {
			case sig := <-pend2.Signals():
				if sig.Kind != broker.SigReply || sig.Reply.Text != "answer to the second" {
					t.Fatalf("delivered %+v", sig)
				}
			case <-time.After(time.Second):
				t.Fatal("the accepted reply was not delivered")
			}
		})
	}
}

// brain_release(to=upstream) sends the pending turn upstream and pins the
// session: later turns never queue for agents. to=queue does not pin.
func TestReleaseUpstreamPinsSession(t *testing.T) {
	h := newHarness(t)
	h.attach()
	const sess = "exp12-worker-i41"
	route := "agent:claude-code"
	_, disp, sigs := h.runModelPort(h.rr(sess, route, "fail", mustReq(msg("user", "x"))))
	sessID, lease := h.claimFirst(t)
	if d := <-disp; d != broker.DispStream {
		t.Fatalf("disp = %v", d)
	}
	if err := h.b.Release(h.ctx, h.p, sessID, lease, "upstream"); err != nil {
		t.Fatalf("release: %v", err)
	}
	select {
	case sig := <-sigs:
		if sig.Kind != broker.SigUpstream {
			t.Fatalf("the committed turn should be copied from upstream, got %+v", sig)
		}
	case <-time.After(time.Second):
		t.Fatal("no upstream signal for the released turn")
	}
	if !h.b.Pinned(sess) {
		t.Fatal("the session should be pinned to the upstream")
	}
	st := h.b.Status(h.p)
	if len(st.Pinned) != 1 || st.Pinned[0].Session != sess || st.Pinned[0].TaskID != 12 || st.Pinned[0].Role != core.RoleWorker {
		t.Fatalf("status pinned = %+v", st.Pinned)
	}
	// A later turn (one that raced the model port's pin check) goes upstream
	// at once although an agent is attached, and is never claimable.
	h.attach()
	_, disp2, _ := h.runModelPort(h.rr(sess, route, "wait", mustReq(msg("user", "x"), msg("user", "y"))))
	select {
	case d := <-disp2:
		if d != broker.DispUpstream {
			t.Fatalf("a pinned session's turn should pass upstream, got %v", d)
		}
	case <-time.After(time.Second):
		t.Fatal("a pinned session's turn waited for an agent")
	}
	if sums, _ := h.b.Next(h.ctx, h.p, broker.Filter{}, 0); len(sums) != 0 {
		t.Fatalf("a pinned session must not be offered: %+v", sums)
	}

	// to=queue does not pin.
	const other = "exp12-planner"
	h.b.Register(h.rr(other, route, "wait", mustReq(msg("user", "plan"))))
	l2, _, _, err := h.b.Claim(h.ctx, h.p, other)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.b.Release(h.ctx, h.p, other, l2, "queue"); err != nil {
		t.Fatal(err)
	}
	if h.b.Pinned(other) {
		t.Error("release to the queue must not pin")
	}
}

// A pinned session is forgotten, and its pin with it, only after 10 × the
// lease TTL with no turn; every turn the model port sends upstream keeps it.
func TestPinnedSessionLifetime(t *testing.T) {
	const ttl = time.Minute
	b, clk, p := clockedBroker(t, ttl)
	ctx := context.Background()
	const sess = "exp12-worker-i41"
	h := &harness{b: b, p: p, ctx: ctx}
	b.Register(h.rr(sess, "agent:claude-code", "wait", mustReq(msg("user", "x"))))
	lease, _, _, err := b.Claim(ctx, p, sess)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Release(ctx, p, sess, lease, "upstream"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		clk.Add(5 * ttl)
		b.Sweep()
		if !b.Pinned(sess) {
			t.Fatalf("an active pinned session was forgotten after %s", time.Duration(i+1)*5*ttl)
		}
	}
	clk.Add(10*ttl + time.Second)
	b.Sweep()
	if b.Pinned(sess) {
		t.Fatal("an idle pinned session should be forgotten after 10 × the lease TTL")
	}
}

// A new holder gets a full claim view (rules, system prompt, tools, pending)
// with its own lease in the header, even when another agent saw the turn.
func TestReclaimGetsFreshClaimView(t *testing.T) {
	h := newHarness(t)
	other := core.Principal{ID: "p_codex", Label: "codex"}
	h.acc.AddPrincipal(other, "tok-codex")
	h.acc.Grant(other.ID, 12, core.GrantSession)
	h.attach()
	const sess = "exp12-worker-i41"
	route := "agent"
	h.b.Register(h.rr(sess, route, "wait", mustReq(msg("system", "you are a worker"), msg("user", "enumerate"))))
	l1, _, _, err := h.b.Claim(h.ctx, h.p, sess)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.b.Reply(h.ctx, h.p, sess, l1, broker.Reply{ToolCalls: []broker.ToolCall{{Name: "Bash", Arguments: `{}`}}}, 0); err != nil {
		t.Fatal(err)
	}
	h.b.Register(h.rr(sess, route, "wait", mustReq(msg("system", "you are a worker"), msg("user", "enumerate"), asstCall("call_q"), toolRes("call_q", "port 22 open"))))
	if wr, err := h.b.Wait(h.ctx, h.p, sess, l1, 100*time.Millisecond); err != nil || wr.Kind != "delta" {
		t.Fatalf("wait = %+v, %v", wr, err)
	}
	if err := h.b.Release(h.ctx, h.p, sess, l1, "queue"); err != nil {
		t.Fatal(err)
	}
	l2, _, view, err := h.b.Claim(h.ctx, other, sess)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"SERVING RULES", "you are a worker", "TOOLS (1)", "PENDING (1 message(s) to answer)", "port 22 open", "lease " + l2} {
		if !strings.Contains(view, want) {
			t.Errorf("the new holder's claim view lacks %q", want)
		}
	}
	if strings.Contains(view, l1) {
		t.Error("the claim view must not carry the previous holder's lease")
	}
}

// Claim and delta views, and brain_read pages, fit the MCP result cap with
// room for the claim's LEASE line, whatever the history or pending sizes.
func TestViewsFitResultCap(t *testing.T) {
	acc := fakes.NewAccess()
	p := core.Principal{ID: "p_cc", Label: "claude-code"}
	acc.AddPrincipal(p, "tok")
	acc.Grant(p.ID, 12, core.GrantSession)
	const capChars = 20000
	b := broker.New(acc, fakes.NewResolver(), fakes.NewRouteStore(), fakes.NewRecorder(), broker.Options{ViewChars: capChars, JanitorInterval: time.Hour})
	t.Cleanup(b.Close)
	ctx := context.Background()
	h := &harness{b: b, p: p, ctx: ctx}
	const sess = "exp12-worker-i41"

	msgs := []oai.Message{msg("system", strings.Repeat("doctrine line\n", 2000)), msg("user", "start")}
	for i := 0; i < 50; i++ {
		id := fmt.Sprintf("call_%02d", i)
		msgs = append(msgs, asstCall(id), toolRes(id, strings.Repeat("o", 4000)))
	}
	msgs = append(msgs, asstCall("call_big"), toolRes("call_big", "BIG\n"+strings.Repeat("b", 200000)))
	b.Register(h.rr(sess, "agent", "wait", mustReq(msgs...)))
	lease, exp, view, err := b.Claim(ctx, p, sess)
	if err != nil {
		t.Fatal(err)
	}
	result := fmt.Sprintf("LEASE %s (expires %s)\n\n%s", lease, exp.UTC().Format(time.RFC3339), view)
	if len(result) > capChars {
		t.Fatalf("claim result is %d bytes, cap %d", len(result), capChars)
	}
	if !strings.Contains(view, "BIG") || !strings.Contains(view, "brain_read part=message index=") || !strings.HasSuffix(view, "tool_calls[])") {
		t.Error("the claim view should show the pending result's head, its pointer and the NEXT line")
	}
	page, err := b.Read(p, sess, "history", 0, 0, 1<<26)
	if err != nil {
		t.Fatal(err)
	}
	if len(page) > capChars-256 || !strings.Contains(page, "brain_read part=history offset=") {
		t.Fatalf("a history page is %d bytes (cap %d) or lost its pointer", len(page), capChars)
	}

	// The follow-up turn's delta fits too.
	if _, err := b.Reply(ctx, p, sess, lease, broker.Reply{ToolCalls: []broker.ToolCall{{Name: "Bash", Arguments: `{}`}}}, 0); err != nil {
		t.Fatal(err)
	}
	msgs = append(msgs, asstCall("call_zz"), toolRes("call_zz", "NEXT\n"+strings.Repeat("n", 300000)))
	b.Register(h.rr(sess, "agent", "wait", mustReq(msgs...)))
	wr, err := b.Wait(ctx, p, sess, lease, time.Second)
	if err != nil || wr.Kind != "delta" {
		t.Fatalf("wait = %+v, %v", wr.Kind, err)
	}
	if len(wr.Text) > capChars {
		t.Fatalf("delta view is %d bytes, cap %d", len(wr.Text), capChars)
	}
}

// Regression (plan §6.3 "Expiry"; found while building the e2e suite): when an
// agent claims a turn and then goes silent, its lease expires and the turn
// goes back to the queue; if no agent claims it again within attach_timeout,
// on_absent applies. Before the fix such a turn waited for ever on keep-alives
// whatever on_absent said. The stream is already committed, so upstream copies
// the upstream answer into it and fail aborts it; wait keeps it claimable.
func TestExpiredLeaseFallsBackPerOnAbsent(t *testing.T) {
	for _, tc := range []struct {
		onAbsent string
		keep     bool // the turn stays open and claimable
		want     broker.SignalKind
	}{
		{onAbsent: core.AbsentUpstream, want: broker.SigUpstream},
		{onAbsent: core.AbsentFail, want: broker.SigAbort},
		{onAbsent: core.AbsentWait, keep: true},
	} {
		t.Run(tc.onAbsent, func(t *testing.T) {
			h := newHarness(t) // lease TTL 300ms, attach_timeout 300ms, janitor 10ms
			h.attach()
			const sess = "exp12-worker-i41"
			_, disp, sigs := h.runModelPort(h.rr(sess, "agent:claude-code", tc.onAbsent, req(t, msg("user", "x"))))
			if _, lease := h.claimFirst(t); lease == "" {
				t.Fatal("no lease")
			}
			if d := <-disp; d != broker.DispStream {
				t.Fatalf("disposition = %v, want stream", d)
			}
			claimed := time.Now()
			if tc.keep {
				select {
				case sig := <-sigs:
					t.Fatalf("on_absent=wait: got signal %v, want the turn kept open", sig.Kind)
				case <-time.After(1500 * time.Millisecond):
				}
				sums, _ := h.b.Next(h.ctx, h.p, broker.Filter{}, 0)
				if len(sums) != 1 || sums[0].Session != sess {
					t.Fatalf("on_absent=wait: the turn is not claimable again: %+v", sums)
				}
				return
			}
			select {
			case sig := <-sigs:
				if sig.Kind != tc.want {
					t.Fatalf("signal %v, want %v", sig.Kind, tc.want)
				}
				// TTL, then attach_timeout again.
				if el := time.Since(claimed); el < 550*time.Millisecond {
					t.Errorf("on_absent applied %s after the claim, before lease TTL + attach_timeout", el)
				}
			case <-time.After(3 * time.Second):
				t.Fatalf("on_absent=%s never applied after the lease expired", tc.onAbsent)
			}
			if sums, _ := h.b.Next(h.ctx, h.p, broker.Filter{}, 0); len(sums) != 0 {
				t.Errorf("the turn is still offered after on_absent: %+v", sums)
			}
		})
	}
}

// A turn claimed again after its lease expired is the new holder's: the
// attach_timeout that started at the expiry no longer applies.
func TestReclaimAfterExpiryCancelsFallback(t *testing.T) {
	h := newHarness(t)
	h.attach()
	const sess = "exp12-worker-i41"
	_, disp, sigs := h.runModelPort(h.rr(sess, "agent:claude-code", core.AbsentUpstream, req(t, msg("user", "x"))))
	h.claimFirst(t)
	if d := <-disp; d != broker.DispStream {
		t.Fatalf("disposition = %v", d)
	}
	time.Sleep(400 * time.Millisecond) // past the 300ms TTL: requeued
	lease, _, _, err := h.b.Claim(h.ctx, h.p, sess)
	if err != nil {
		t.Fatalf("claim again: %v", err)
	}
	// Keep the new lease alive past the old fallback deadline.
	for i := 0; i < 4; i++ {
		time.Sleep(100 * time.Millisecond)
		if _, err := h.b.Read(h.p, sess, "history", 0, 0, 0); err != nil {
			t.Fatalf("read: %v", err)
		}
	}
	select {
	case sig := <-sigs:
		t.Fatalf("got signal %v while the new holder was active", sig.Kind)
	default:
	}
	if _, err := h.b.Reply(h.ctx, h.p, sess, lease, broker.Reply{Text: "done"}, 0); err != nil {
		t.Fatalf("reply: %v", err)
	}
	if sig := <-sigs; sig.Kind != broker.SigReply {
		t.Fatalf("signal %v, want the reply", sig.Kind)
	}
}

// brain_release(to=queue) puts a committed turn back in the queue the same
// way: if no agent takes it within attach_timeout, on_absent applies.
func TestReleasedToQueueFallsBack(t *testing.T) {
	h := newHarness(t)
	h.attach()
	const sess = "exp12-worker-i41"
	_, disp, sigs := h.runModelPort(h.rr(sess, "agent:claude-code", core.AbsentUpstream, req(t, msg("user", "x"))))
	_, lease := h.claimFirst(t)
	if d := <-disp; d != broker.DispStream {
		t.Fatalf("disposition = %v", d)
	}
	if err := h.b.Release(h.ctx, h.p, sess, lease, "queue"); err != nil {
		t.Fatalf("release: %v", err)
	}
	released := time.Now()
	select {
	case sig := <-sigs:
		if sig.Kind != broker.SigUpstream {
			t.Fatalf("signal %v, want upstream", sig.Kind)
		}
		if el := time.Since(released); el < 250*time.Millisecond {
			t.Errorf("fell back %s after the release, before attach_timeout", el)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("a released turn nobody took never fell back to on_absent=upstream")
	}
}
