// Package broker coordinates ARTEX's model-port side and the MCP agents that
// answer its turns. One sync.Mutex guards all state; long-polls wait on
// generation channels (a global one and one per session), and every method
// re-checks access (core.Access) after a wait. Durations and the clock are
// injectable through Options for tests.
//
// # Model-port side
//
// The model port calls Register for each agent-route request and drives the
// returned *Pending:
//
//	pend := b.Register(RegisterReq{Session, TaskID, Route, OnAbsent, Request, ReqHash, IntentTitle})
//	switch pend.AwaitClaim(ctx) {          // blocks: attach check + header-commit policy
//	case DispStream:                       // commit 200+SSE, then read pend.Signals()
//	case DispUpstream:                     // on_absent=upstream / uncommitted release → passthrough
//	case DispFail:                         // on_absent=fail → 503
//	case DispCancelled:                    // ARTEX is gone, or another connection has the turn
//	}
//	sig := <-pend.Signals()                // after commit: SigReply | SigUpstream | SigAbort
//	pend.Delivered()                       // the reply is written to ARTEX in full
//
// A Pending is one connection's handle on a turn. pend.Orphan() is called if
// ARTEX's context is cancelled or a write to it fails; the turn is held for
// OrphanGrace, so that an identical retry can take it over, then cancelled. A
// retry moves the turn to its own connection: the old one gets SigAbort, and
// its Orphan does nothing. A reply that was not Delivered is kept and sent on
// the retry.
//
// NoteUpstream(session) tells the broker that the model port sent a request of
// the session to the upstream: the holder's lease ends, with a reason.
//
// # Agent side
//
// All of the following require the session grant on the session's task, and the
// matching principal for an agent:<label> route. A lease is bound to the
// principal ID, never the label. Every Wait, Reply, Read and ToolSchema call of
// the lease holder renews the lease, and it cannot expire while the holder is
// waiting inside Wait or Reply; LeaseTTL of silence loses it. A lease also ends
// when its holder may no longer serve the session (its access was withdrawn, or
// the next turn is routed to another agent), and when the session is over for it: a
// cancelled turn, or a session that moved to the upstream. Wait and Answer then
// return "cancelled" with the reason, and Release(queue) succeeds.
//
// An agent is present, so that a new turn waits for it, for AttachWindow after
// a Next call and for as long as it holds a live lease. The filters of its
// latest Next calls say what it serves.
//
//	Next(ctx, p, Filter{TaskID, Roles}, wait) ([]SessionSummary, error)
//	    Records attachment; returns up to 10 claimable sessions (session id, role,
//	    task, intent id, summary, waiting seconds, route). Long-polls up to wait.
//	Claim(ctx, p, session) (leaseID string, expiry time.Time, view string, err error)
//	    Leases the session and returns a fresh claim view (serving rules + system
//	    page + tool index + earlier history + pending messages), whoever served
//	    the session before.
//	Read(p, session, part, index, offset, limitChars) (string, error)
//	    Pages system|tools|history|message of the current turn; a page and its
//	    pointer fit the view budget whatever limitChars asks.
//	ToolSchema(p, session, names) (string, error)
//	    Full JSON schemas of the named tools, as offered this turn.
//	Reply(ctx, p, session, lease, Reply{Text, Rationale, ToolCalls, Force}, wait) (WaitResult, error)
//	    Validates and delivers the answer, then waits for the next turn. A reply
//	    answers the turn the holder last saw (claim view, delta view or Read):
//	    if the pending turn changed since, it is refused ("turn changed: …")
//	    and nothing reaches ARTEX.
//	Answer(p, session, lease, Reply) (WaitResult, error)
//	    The first half of Reply: delivers without waiting. Kind is "cancelled"
//	    when the turn was gone and nothing was delivered.
//	Wait(ctx, p, session, lease, wait) (WaitResult, error)
//	    The second half: waits for the next turn. A turn the holder has not
//	    answered is returned again at once, with Repeat set.
//	Release(ctx, p, session, lease, to "queue"|"upstream") error
//	    Drops the lease. queue: the pending turn goes back to the queue for any
//	    eligible agent. upstream: the pending turn goes to the upstream
//	    (passthrough before commit, stream copy after; an upstream error aborts
//	    the stream) and the session is pinned to the upstream (Pinned).
//	InFlight(session) []ToolCall
//	    Tool calls of the last answered turn (to match ARTEX approval items).
//
// Views fit min(ViewChars, ResultCap - 256) bytes, so the MCP layer never cuts
// one: the earlier history is dropped first (oldest first), and the rules, the
// pending messages (paged with brain_read pointers when too large) and every
// pointer always stay.
//
// WaitResult.Kind is one of: "delta" (Text is the next view; Repeat says the
// holder has seen that turn before), "running" (InFlight lists the tool calls
// ARTEX is executing, Since how long ago the last answer was), "ended" (a
// text-only reply with no follow-up within EndedGrace), or "cancelled" (Reason
// set; the lease is over). Waiting counts the other sessions the holder could
// claim.
//
// # Routing and status
//
//	SetRoute(ctx, p, task, routes map[core.Role]string, onAbsent) (map[core.Role]string, error)
//	    Persists per-task, per-role overrides via core.RouteStore (operator grant
//	    required). "default" removes an override; on_absent sets the task-wide value.
//	    A refused call stores nothing. The task's turns that no agent has claimed
//	    follow the new route at once.
//	RouteFor(task, role) (route, onAbsent string, ok bool)
//	    The override the model port consults during route resolution.
//	Pinned(session) bool
//	    Whether brain_release(to=upstream) pinned the session; the model port
//	    then passes the turn through to the upstream before any other routing.
//	    The pin lasts until the broker forgets the session: 10 × LeaseTTL with
//	    no turn (each pinned turn touches it), or a restart.
//	NoteCreating(principalID) / DoneCreating(principalID, taskID)
//	    Bracket artex_task_create so a turn for the new task waits for its creator.
//	Status(p) Snapshot
//	    Pending turns, routes, lease count, attached labels and pinned sessions,
//	    filtered to tasks on which the principal holds session or review access.
//	Load(ctx) error
//	    Loads persisted route overrides at startup.
package broker
