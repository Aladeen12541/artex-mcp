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
//	case DispCancelled:                    // ARTEX disconnected before commit
//	}
//	sig := <-pend.Signals()                // after commit: SigReply | SigUpstream | SigAbort
//
// pend.Orphan() is called if ARTEX's context is cancelled; the turn is held for
// OrphanGrace (so an identical retry can revive it) then cancelled.
//
// # Agent side
//
// All of the following require the session grant on the session's task, and the
// matching principal for an agent:<label> route. A lease is bound to the
// principal ID, never the label. Every Wait, Reply, Read and ToolSchema call of
// the lease holder renews the lease, and it cannot expire while the holder is
// waiting inside Wait or Reply; LeaseTTL of silence loses it.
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
//	Wait(ctx, p, session, lease, wait) (WaitResult, error)
//	    Same tail as Reply, without delivering.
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
// WaitResult.Kind is one of: "delta" (Text is the next view), "running"
// (InFlight lists the tool calls ARTEX is executing), "ended" (a text-only reply
// with no follow-up within EndedGrace), or "cancelled" (Reason set).
//
// # Routing and status
//
//	SetRoute(ctx, p, task, routes map[core.Role]string, onAbsent) (map[core.Role]string, error)
//	    Persists per-task, per-role overrides via core.RouteStore (operator grant
//	    required). "default" removes an override; on_absent sets the task-wide value.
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
