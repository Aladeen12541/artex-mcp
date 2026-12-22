package broker_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"artex-mcp/internal/broker"
	"artex-mcp/internal/core"
	"artex-mcp/test/fakes"
)

// stallBroker is a broker with the default durations on a fake clock, whose
// janitor runs only through Sweep, and two agents with access to task 12.
type stallBroker struct {
	*harness
	clk   *fakeClock
	codex core.Principal
}

func newStallBroker(t *testing.T) *stallBroker {
	t.Helper()
	clk := &fakeClock{t: time.Unix(1_800_000_000, 0)}
	acc := fakes.NewAccess()
	cc := core.Principal{ID: "p_cc", Label: "claude-code"}
	codex := core.Principal{ID: "p_codex", Label: "codex"}
	acc.AddPrincipal(cc, "tok")
	acc.AddPrincipal(codex, "tok2")
	acc.Grant(cc.ID, 12, core.GrantSession, core.GrantReview, core.GrantOperator)
	acc.Grant(codex.ID, 12, core.GrantSession, core.GrantReview)
	st := fakes.NewRouteStore()
	b := broker.New(acc, fakes.NewResolver(), st, fakes.NewRecorder(), broker.Options{JanitorInterval: time.Hour, Now: clk.Now})
	t.Cleanup(b.Close)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	return &stallBroker{harness: &harness{b: b, acc: acc, store: st, p: cc, ctx: ctx}, clk: clk, codex: codex}
}

func (h *stallBroker) pass(d time.Duration) {
	h.clk.Add(d)
	h.b.Sweep()
}

func (h *stallBroker) claim(t *testing.T, sess string) string {
	t.Helper()
	lease, _, _, err := h.b.Claim(h.ctx, h.p, sess)
	if err != nil {
		t.Fatalf("claim %s: %v", sess, err)
	}
	return lease
}

func (h *stallBroker) offered(p core.Principal) []string {
	sums, _ := h.b.Next(h.ctx, p, broker.Filter{}, 0)
	var out []string
	for _, s := range sums {
		out = append(out, s.Session)
	}
	return out
}

// disposition runs AwaitClaim with a bound, for turns that may wait.
func disposition(t *testing.T, p *broker.Pending) broker.Disposition {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	d := p.AwaitClaim(ctx)
	if ctx.Err() != nil {
		t.Fatal("the turn still waits")
	}
	return d
}

func signal(p *broker.Pending) (broker.Signal, bool) {
	select {
	case sig := <-p.Signals():
		return sig, true
	default:
		return broker.Signal{}, false
	}
}

var bash = broker.Reply{ToolCalls: []broker.ToolCall{{Name: "Bash", Arguments: "{}"}}}

const planner, worker = "exp12-planner", "exp12-worker-i41"

// While ARTEX waits for the holder's reply, brain_wait returns that turn again.
// It used to say "running", so both sides waited for each other for ever. The
// same goes for a turn whose view was lost with the result that carried it.
func TestWaitReturnsTheHoldersOwnTurn(t *testing.T) {
	h := newStallBroker(t)
	h.attach()
	h.b.Register(h.rr(worker, "agent", "fail", mustReq(msg("user", "first"))))
	lease := h.claim(t, worker)
	res, err := h.b.Wait(h.ctx, h.p, worker, lease, 0)
	if err != nil || res.Kind != "delta" || !strings.Contains(res.Text, "first") {
		t.Fatalf("wait on the claimed turn = %q %q, %v; want its view", res.Kind, res.Text, err)
	}

	h.b.Reply(h.ctx, h.p, worker, lease, bash, 0)
	h.b.Register(h.rr(worker, "agent", "fail", mustReq(msg("user", "first"), asstCall("c1"), toolRes("c1", "second"))))
	for i := range 3 { // the first result may never have arrived
		res, err := h.b.Wait(h.ctx, h.p, worker, lease, 0)
		if err != nil || res.Kind != "delta" || !strings.Contains(res.Text, "second") {
			t.Fatalf("wait %d = %q %q, %v; want the new turn", i+1, res.Kind, res.Text, err)
		}
	}
	if _, err := h.b.Reply(h.ctx, h.p, worker, lease, broker.Reply{Text: "done"}, 0); err != nil {
		t.Fatalf("reply after repeated waits: %v", err)
	}
}

// After "cancelled" the session's next turn is offered in brain_next: the lease
// used to swallow it for up to five minutes.
func TestNextTurnAfterCancelledIsOffered(t *testing.T) {
	for _, told := range []bool{true, false} { // whether the holder heard of the cancellation first
		h := newStallBroker(t)
		h.attach()
		pend := h.b.Register(h.rr(planner, "agent", "fail", mustReq(msg("user", "round 1"))))
		lease := h.claim(t, planner)
		pend.Orphan()
		h.pass(21 * time.Second)
		if told {
			if res, err := h.b.Wait(h.ctx, h.p, planner, lease, 0); err != nil || res.Kind != "cancelled" {
				t.Fatalf("wait = %q, %v; want cancelled", res.Kind, err)
			}
		}
		h.b.Register(h.rr(planner, "agent", "fail", mustReq(msg("user", "round 2"))))
		if got := h.offered(h.p); len(got) != 1 {
			t.Fatalf("told=%v: brain_next offers %v, want the session's next turn", told, got)
		}
		// The old lease keeps saying why it is over, and releasing it is fine.
		for range 2 {
			res, err := h.b.Wait(h.ctx, h.p, planner, lease, 0)
			if err != nil || res.Kind != "cancelled" || !strings.Contains(res.Reason, "did not retry") {
				t.Fatalf("told=%v: old lease: %q %q, %v; want the cancellation", told, res.Kind, res.Reason, err)
			}
		}
		if err := h.b.Release(h.ctx, h.p, planner, lease, "queue"); err != nil {
			t.Errorf("told=%v: releasing a lease that is over: %v", told, err)
		}
		if got := h.offered(h.p); len(got) != 1 {
			t.Errorf("told=%v: the release took the turn away: %v", told, got)
		}
	}
}

// An agent that holds a live lease is present, though it last called
// brain_next longer than attach_window ago. New sessions used to be refused at
// once while it worked. Its poll's filter still says what it serves, and once
// its lease is gone it is absent again.
func TestBusyAgentIsPresent(t *testing.T) {
	h := newStallBroker(t)
	h.b.Next(h.ctx, h.p, broker.Filter{Roles: []core.Role{core.RolePlanner, core.RoleWorker}}, 0)
	h.b.Register(h.rr(planner, "agent", "fail", mustReq(msg("user", "plan"))))
	h.claim(t, planner)
	h.pass(4 * time.Minute) // thinking

	if st := h.b.Status(h.p); len(st.AttachedLabels) != 1 {
		t.Errorf("attached labels = %v, want the busy agent", st.AttachedLabels)
	}
	if d := disposition(t, h.b.Register(h.rr("exp12-main", "agent", "fail", mustReq(msg("user", "hi"))))); d != broker.DispFail {
		t.Errorf("a role the agent does not poll for: disposition %v, want an immediate failure", d)
	}
	pend := h.b.Register(h.rr(worker, "agent", "fail", mustReq(msg("user", "work"))))
	got := make(chan broker.Disposition, 1)
	go func() { got <- pend.AwaitClaim(h.ctx) }()
	select {
	case d := <-got:
		t.Fatalf("disposition %v at once: the busy agent counts as absent", d)
	case <-time.After(50 * time.Millisecond):
	}
	h.claim(t, worker)
	if d := <-got; d != broker.DispStream {
		t.Fatalf("disposition %v after the claim, want stream", d)
	}

	h.pass(6 * time.Minute) // silent beyond both leases
	h.b.Sweep()
	if d := disposition(t, h.b.Register(h.rr("exp12-worker-i42", "agent", "fail", mustReq(msg("user", "more"))))); d != broker.DispFail {
		t.Errorf("an agent whose leases ran out: disposition %v, want an immediate failure", d)
	}
}

// A holder is told of other sessions that wait for an agent.
func TestHolderHearsOfWaitingSessions(t *testing.T) {
	h := newStallBroker(t)
	h.attach()
	h.b.Register(h.rr(planner, "agent", "wait", mustReq(msg("user", "plan"))))
	lease := h.claim(t, planner)
	h.b.Register(h.rr(worker, "agent", "wait", mustReq(msg("user", "work"))))
	res, err := h.b.Reply(h.ctx, h.p, planner, lease, bash, 0)
	if err != nil || res.Kind != "running" || res.Waiting != 0 {
		t.Fatalf("at once: %+v, %v; want running and nobody waiting yet", res, err)
	}
	h.pass(30 * time.Second)
	if res, err = h.b.Wait(h.ctx, h.p, planner, lease, 0); err != nil || res.Waiting != 1 || res.Since != 30*time.Second {
		t.Fatalf("after 30s: %+v, %v; want one waiting session and 30s without a turn", res, err)
	}
}

// A reply given while ARTEX is disconnected reaches its retry. It used to be
// dropped: the agent heard "running" and the retry became a new turn.
func TestReplyWhileDisconnectedReachesTheRetry(t *testing.T) {
	h := newStallBroker(t)
	h.attach()
	r := mustReq(msg("user", "x"))
	pend := h.b.Register(h.rr(worker, "agent", "fail", r))
	lease := h.claim(t, worker)
	pend.Orphan()
	h.pass(10 * time.Second)
	if _, err := h.b.Reply(h.ctx, h.p, worker, lease, bash, 0); err != nil {
		t.Fatal(err)
	}
	retry := h.b.Register(h.rr(worker, "agent", "fail", r))
	if retry.Seq() != pend.Seq() || disposition(t, retry) != broker.DispStream {
		t.Fatalf("the retry is turn %d, want turn %d again", retry.Seq(), pend.Seq())
	}
	sig, ok := signal(retry)
	if !ok || sig.Kind != broker.SigReply || len(sig.Reply.ToolCalls) != 1 {
		t.Fatalf("the retry got %+v, want the reply", sig)
	}
}

// The same when the connection drops after the reply was handed to the model
// port but before it was written; a reply that did arrive is not sent twice.
func TestUndeliveredReplyIsKept(t *testing.T) {
	h := newStallBroker(t)
	h.attach()
	r := mustReq(msg("user", "x"))
	pend := h.b.Register(h.rr(worker, "agent", "fail", r))
	lease := h.claim(t, worker)
	h.b.Reply(h.ctx, h.p, worker, lease, bash, 0)
	pend.Orphan()
	h.pass(10 * time.Second)
	retry := h.b.Register(h.rr(worker, "agent", "fail", r))
	sig, ok := signal(retry)
	if !ok || sig.Kind != broker.SigReply {
		t.Fatalf("the retry got %+v, want the reply", sig)
	}
	retry.Delivered()
	if again := h.b.Register(h.rr(worker, "agent", "fail", r)); again.Seq() == retry.Seq() {
		t.Error("a delivered turn answered an identical later request")
	}
}

// If ARTEX never comes back for the reply, the agent hears that, not "running".
func TestLostReplyIsReported(t *testing.T) {
	h := newStallBroker(t)
	h.attach()
	pend := h.b.Register(h.rr(worker, "agent", "fail", mustReq(msg("user", "x"))))
	lease := h.claim(t, worker)
	pend.Orphan()
	h.b.Reply(h.ctx, h.p, worker, lease, bash, 0)
	h.pass(21 * time.Second)
	res, err := h.b.Wait(h.ctx, h.p, worker, lease, 0)
	if err != nil || res.Kind != "cancelled" || !strings.Contains(res.Reason, "before it received your reply") {
		t.Fatalf("wait = %q %q, %v; want cancelled", res.Kind, res.Reason, err)
	}
}

// A turn nobody held when ARTEX's connection dropped can be claimed after the
// retry. It used to come back as claimed by nobody: no agent could answer it
// and nothing ended it.
func TestRevivedTurnWithoutHolderIsClaimable(t *testing.T) {
	h := newStallBroker(t)
	r := mustReq(msg("user", "x"))
	pend := h.b.Register(h.rr(worker, "agent", "wait", r))
	h.clk.Add(5 * time.Minute) // past the header deadline: committed, unclaimed
	if d := disposition(t, pend); d != broker.DispStream {
		t.Fatalf("disposition %v", d)
	}
	pend.Orphan()
	retry := h.b.Register(h.rr(worker, "agent", "wait", r))
	if got := h.offered(h.p); len(got) != 1 {
		t.Fatalf("brain_next offers %v, want the revived turn", got)
	}
	lease := h.claim(t, worker)
	if _, err := h.b.Reply(h.ctx, h.p, worker, lease, broker.Reply{Text: "ok"}, 0); err != nil {
		t.Fatal(err)
	}
	if sig, ok := signal(retry); !ok || sig.Kind != broker.SigReply {
		t.Fatalf("the retry got %+v, want the reply", sig)
	}
}

// Once a retry took a turn over, the old connection's late goodbye changes
// nothing, and the reply goes to the retry alone.
func TestOldConnectionCannotOrphanTheRetry(t *testing.T) {
	h := newStallBroker(t)
	h.attach()
	r := mustReq(msg("user", "x"))
	old := h.b.Register(h.rr(worker, "agent", "fail", r))
	lease := h.claim(t, worker)
	retry := h.b.Register(h.rr(worker, "agent", "fail", r))
	old.Orphan()
	h.pass(25 * time.Second)
	if _, err := h.b.Reply(h.ctx, h.p, worker, lease, bash, 0); err != nil {
		t.Fatal(err)
	}
	if sig, ok := signal(old); !ok || sig.Kind != broker.SigAbort {
		t.Errorf("the old connection got %+v (%v), want an abort", sig, ok)
	}
	if sig, ok := signal(retry); !ok || sig.Kind != broker.SigReply {
		t.Fatalf("the retry got %+v (%v), want the reply", sig, ok)
	}
}

// brain_route applies to a turn that is already waiting for an agent.
func TestRouteChangeReachesAWaitingTurn(t *testing.T) {
	wait := func(t *testing.T, h *stallBroker, rr broker.RegisterReq) <-chan broker.Disposition {
		t.Helper()
		p := h.b.Register(rr)
		got := make(chan broker.Disposition, 1)
		go func() { got <- p.AwaitClaim(h.ctx) }()
		time.Sleep(20 * time.Millisecond)
		return got
	}
	want := func(t *testing.T, got <-chan broker.Disposition, d broker.Disposition) {
		t.Helper()
		select {
		case g := <-got:
			if g != d {
				t.Fatalf("disposition %v, want %v", g, d)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("the waiting turn ignores brain_route")
		}
	}
	set := func(t *testing.T, h *stallBroker, route, onAbsent string) {
		t.Helper()
		var routes map[core.Role]string
		if route != "" {
			routes = map[core.Role]string{core.RoleWorker: route}
		}
		if _, err := h.b.SetRoute(h.ctx, h.p, 12, routes, onAbsent); err != nil {
			t.Fatal(err)
		}
	}
	r := mustReq(msg("user", "x"))

	t.Run("to the upstream", func(t *testing.T) {
		h := newStallBroker(t)
		got := wait(t, h, h.rr(worker, "agent", "wait", r))
		set(t, h, "upstream", "")
		want(t, got, broker.DispUpstream)
	})
	t.Run("to the upstream after the headers", func(t *testing.T) {
		h := newStallBroker(t)
		p := h.b.Register(h.rr(worker, "agent", "wait", r))
		h.clk.Add(5 * time.Minute)
		if d := disposition(t, p); d != broker.DispStream {
			t.Fatalf("disposition %v", d)
		}
		set(t, h, "upstream", "")
		if sig, ok := signal(p); !ok || sig.Kind != broker.SigUpstream {
			t.Fatalf("signal %+v (%v), want upstream", sig, ok)
		}
	})
	t.Run("to another agent", func(t *testing.T) {
		h := newStallBroker(t)
		h.acc.Revoke(h.codex.ID, 12, core.GrantSession)
		got := wait(t, h, h.rr(worker, "agent:claude-code", "wait", r))
		set(t, h, "agent:codex", "")
		if s := h.offered(h.codex); len(s) != 1 {
			t.Fatalf("codex is offered %v, want the waiting turn", s)
		}
		if s := h.offered(h.p); len(s) != 0 {
			t.Errorf("claude-code is still offered %v", s)
		}
		if _, _, _, err := h.b.Claim(h.ctx, h.codex, worker); err != nil {
			t.Fatal(err)
		}
		want(t, got, broker.DispStream)
	})
	t.Run("on_absent", func(t *testing.T) {
		h := newStallBroker(t)
		h.clk.Add(-3 * time.Minute)
		got := wait(t, h, h.rr(worker, "agent", "wait", r))
		h.clk.Add(3 * time.Minute) // past attach_timeout
		set(t, h, "", "fail")
		want(t, got, broker.DispFail)
	})
	t.Run("override removed", func(t *testing.T) {
		h := newStallBroker(t)
		set(t, h, "agent", "")
		rr := h.rr(worker, "agent", "wait", r)
		rr.DefaultRoute = "upstream" // agent_roles sends the role upstream
		got := wait(t, h, rr)
		set(t, h, "default", "")
		want(t, got, broker.DispUpstream)
	})
}

// A session handed to another agent, or whose holder lost its access, is not
// kept for the old holder: the new agent sees its turn at once, not when the
// lease runs out.
func TestLeaseEndsWithTheRightToServe(t *testing.T) {
	next := mustReq(msg("user", "x"), asstCall("c1"), toolRes("c1", "ok"))
	start := func(t *testing.T) (*stallBroker, string) {
		h := newStallBroker(t)
		h.attach()
		h.b.Register(h.rr(planner, "agent", "fail", mustReq(msg("user", "x"))))
		lease := h.claim(t, planner)
		h.b.Reply(h.ctx, h.p, planner, lease, bash, 0)
		return h, lease
	}
	t.Run("routed to another agent", func(t *testing.T) {
		h, lease := start(t)
		h.b.Register(h.rr(planner, "agent:codex", "fail", next))
		if got := h.offered(h.codex); len(got) != 1 {
			t.Fatalf("codex is offered %v, want its turn at once", got)
		}
		if _, err := h.b.Wait(h.ctx, h.p, planner, lease, 0); err == nil || !strings.Contains(err.Error(), "access denied") {
			t.Errorf("old holder: %v, want access denied", err)
		}
	})
	t.Run("access revoked mid-turn", func(t *testing.T) {
		h, _ := start(t)
		h.b.Register(h.rr(planner, "agent", "fail", next)) // claimed for the holder
		h.acc.Revoke(h.p.ID, 12, core.GrantSession)
		h.b.Sweep()
		if got := h.offered(h.codex); len(got) != 1 {
			t.Fatalf("codex is offered %v, want the revoked agent's turn", got)
		}
	})
}

// When the model port sends a session's request to the upstream, the holder of
// its lease hears that no turn will come. It used to hear "running" for ever.
func TestHolderHearsTheSessionMovedUpstream(t *testing.T) {
	h := newStallBroker(t)
	h.attach()
	h.b.Register(h.rr(planner, "agent", "fail", mustReq(msg("user", "x"))))
	lease := h.claim(t, planner)
	h.b.Reply(h.ctx, h.p, planner, lease, bash, 0)
	got := make(chan broker.WaitResult, 1)
	go func() {
		res, _ := h.b.Wait(h.ctx, h.p, planner, lease, 30*time.Second)
		got <- res
	}()
	time.Sleep(20 * time.Millisecond)
	h.b.NoteUpstream(planner)
	select {
	case res := <-got:
		if res.Kind != "cancelled" || !strings.Contains(res.Reason, "upstream") {
			t.Fatalf("wait = %q %q, want cancelled: moved to the upstream", res.Kind, res.Reason)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the holder still waits")
	}
}

// A brain_route call that is refused, or that the store cannot save, changes
// nothing: part of it used to be stored and to take effect after a restart.
func TestRefusedRouteStoresNothing(t *testing.T) {
	stored := func(h *stallBroker) map[core.Role]string {
		rs, _ := h.store.LoadRoutes(h.ctx)
		out := map[core.Role]string{}
		for _, r := range rs {
			out[r.Role] = r.Route + r.OnAbsent
		}
		return out
	}
	h := newStallBroker(t)
	for _, bad := range []struct {
		routes   map[core.Role]string
		onAbsent string
	}{
		{map[core.Role]string{core.RoleWorker: "upstream"}, "never"},
		{map[core.Role]string{core.RoleWorker: "upstream", core.RolePlanner: "deepseek"}, "wait"},
	} {
		if _, err := h.b.SetRoute(h.ctx, h.p, 12, bad.routes, bad.onAbsent); err == nil {
			t.Fatalf("%+v was accepted", bad)
		}
		if got := stored(h); len(got) != 0 {
			t.Fatalf("%+v was refused, yet stored %v", bad, got)
		}
	}

	fs := &failingStore{RouteStore: h.store}
	b := broker.New(h.acc, fakes.NewResolver(), fs, fakes.NewRecorder(), broker.Options{JanitorInterval: time.Hour})
	t.Cleanup(b.Close)
	if _, err := b.SetRoute(h.ctx, h.p, 12, map[core.Role]string{core.RoleWorker: "upstream"}, ""); err != nil {
		t.Fatal(err)
	}
	fs.failOnAbsent = true
	if _, err := b.SetRoute(h.ctx, h.p, 12, map[core.Role]string{core.RoleWorker: "agent", core.RolePlanner: "agent"}, "wait"); err == nil {
		t.Fatal("the store failed, the call did not")
	}
	if got := stored(h); len(got) != 1 || got[core.RoleWorker] != "upstream" {
		t.Errorf("after a failed save the store holds %v, want the earlier worker override alone", got)
	}
}

type failingStore struct {
	*fakes.RouteStore
	failOnAbsent bool
}

func (s *failingStore) SaveRoute(ctx context.Context, r core.RouteOverride) error {
	if s.failOnAbsent && r.OnAbsent != "" {
		return errors.New("database is locked")
	}
	return s.RouteStore.SaveRoute(ctx, r)
}

// A text-only reply ends the conversation only once ARTEX has it and asks
// nothing more. While a later turn is open, or the reply itself has not reached
// ARTEX, brain_wait keeps waiting, and hears at once when ARTEX gives up.
func TestEndedIsNotSaidOfAnOpenTurn(t *testing.T) {
	wait := func(t *testing.T, h *stallBroker, lease string) broker.WaitResult {
		t.Helper()
		got := make(chan broker.WaitResult, 1)
		go func() {
			res, _ := h.b.Wait(h.ctx, h.p, planner, lease, 40*time.Second)
			got <- res
		}()
		time.Sleep(50 * time.Millisecond) // let it wait
		h.pass(10 * time.Second)          // the orphan grace is over
		select {
		case res := <-got:
			return res
		case <-time.After(2 * time.Second):
			t.Fatal("brain_wait was not woken")
			return broker.WaitResult{}
		}
	}
	text := broker.Reply{Text: "done"}
	t.Run("a later turn dropped", func(t *testing.T) {
		h := newStallBroker(t)
		h.attach()
		h.b.Register(h.rr(planner, "agent", "fail", mustReq(msg("user", "x")))).Delivered()
		lease := h.claim(t, planner)
		h.b.Reply(h.ctx, h.p, planner, lease, text, 0)
		pend := h.b.Register(h.rr(planner, "agent", "fail", mustReq(msg("user", "x"), msg("assistant", "done"), msg("user", "more"))))
		h.b.Wait(h.ctx, h.p, planner, lease, 0) // shown to the holder
		pend.Orphan()
		h.pass(12 * time.Second)
		if res := wait(t, h, lease); res.Kind != "cancelled" || !strings.Contains(res.Reason, "disconnected") {
			t.Errorf("wait = %q %q, want cancelled", res.Kind, res.Reason)
		}
	})
	t.Run("the reply not received", func(t *testing.T) {
		h := newStallBroker(t)
		h.attach()
		pend := h.b.Register(h.rr(planner, "agent", "fail", mustReq(msg("user", "x"))))
		lease := h.claim(t, planner)
		pend.Orphan()
		h.b.Reply(h.ctx, h.p, planner, lease, text, 0)
		h.pass(12 * time.Second)
		if res := wait(t, h, lease); res.Kind != "cancelled" || !strings.Contains(res.Reason, "before it received your reply") {
			t.Errorf("wait = %q %q, want cancelled", res.Kind, res.Reason)
		}
	})
}
