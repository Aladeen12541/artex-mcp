package broker

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"log/slog"
	"slices"
	"sync"
	"time"

	"artex-mcp/internal/core"
	"artex-mcp/internal/delta"
	"artex-mcp/internal/oai"
	"artex-mcp/internal/session"
	"artex-mcp/internal/validate"
)

// Options configures a Broker. Durations and the clock are injectable for
// tests; zero values fall back to the plan's defaults (§5).
type Options struct {
	LeaseTTL        time.Duration // default 5m
	MaxWait         time.Duration // cap on any wait_s, default 40s
	OrphanGrace     time.Duration // default 20s
	AttachWindow    time.Duration // default 90s
	AttachTimeout   time.Duration // default 120s
	HeaderDeadline  time.Duration // default 4m (only reached with on_absent=wait)
	EndedGrace      time.Duration // default 10s
	JanitorInterval time.Duration // default 5s
	ViewChars       int           // default 20000
	ResultCap       int           // the MCP layer's cap on one tool result; default ViewChars
	ServingRules    string        // default delta.DefaultServingRules
	DefaultOnAbsent string        // default "fail"
	Now             func() time.Time
	Logger          *slog.Logger
}

func (o *Options) withDefaults() {
	if o.LeaseTTL == 0 {
		o.LeaseTTL = 5 * time.Minute
	}
	if o.MaxWait == 0 {
		o.MaxWait = 40 * time.Second
	}
	if o.OrphanGrace == 0 {
		o.OrphanGrace = 20 * time.Second
	}
	if o.AttachWindow == 0 {
		o.AttachWindow = 90 * time.Second
	}
	if o.AttachTimeout == 0 {
		o.AttachTimeout = 120 * time.Second
	}
	if o.HeaderDeadline == 0 {
		o.HeaderDeadline = 4 * time.Minute
	}
	if o.EndedGrace == 0 {
		o.EndedGrace = 10 * time.Second
	}
	if o.JanitorInterval == 0 {
		o.JanitorInterval = 5 * time.Second
	}
	if o.ViewChars == 0 {
		o.ViewChars = 20000
	}
	if o.ResultCap == 0 {
		o.ResultCap = o.ViewChars
	}
	if o.ServingRules == "" {
		o.ServingRules = delta.DefaultServingRules
	}
	if o.DefaultOnAbsent == "" {
		o.DefaultOnAbsent = core.AbsentFail
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
}

// Broker coordinates sessions, pending turns, leases and routing between the
// model port (ARTEX's side) and MCP agents. One mutex guards all state; waiters
// use generation channels.
type Broker struct {
	mu       sync.Mutex
	opts     Options
	access   core.Access
	resolver core.TaskResolver
	store    core.RouteStore
	val      *validate.Validator

	sessions map[string]*sessionState
	routes   map[int64]map[core.Role]core.RouteOverride
	attach   map[string][]attachment // principal → its brain_next polls, one per filter
	creating map[string]int

	gen         chan struct{}
	quit        chan struct{}
	janitorDone chan struct{}
}

// attachment is one brain_next poll: what the agent asked for, and when.
type attachment struct {
	taskID int64 // 0 = unfiltered
	roles  []core.Role
	at     time.Time
}

// wants reports whether the poll's filter covers a role of a task.
func (a attachment) wants(taskID int64, role core.Role) bool {
	return (a.taskID == 0 || a.taskID == taskID) && (len(a.roles) == 0 || slices.Contains(a.roles, role))
}

type leaseState struct {
	id        string
	principal string
	expires   time.Time
	seen      int // seq of the turn last shown to the holder (claim, delta view or brain_read)
	waiters   int // brain_wait/brain_reply calls of the holder now waiting; the lease does not expire meanwhile
}

// endedLease remembers a lease the broker ended for a reason its holder should
// hear, so the holder's next call says why instead of "lease expired".
type endedLease struct {
	id, principal, reason string
}

type turnState int

const (
	tsPending turnState = iota
	tsClaimed
	tsAnswered
	tsOrphaned
	tsCancelled
	tsUpstreamed
)

func isLive(s turnState) bool {
	return s == tsPending || s == tsClaimed || s == tsOrphaned
}

type turn struct {
	id         string
	seq        int
	reqHash    string
	req        *oai.Request
	tools      []oai.Tool
	onAbsent   string
	state      turnState
	claimedBy  string // the principal that holds the turn or answered it; "" in the queue
	lastHolder string // like claimedBy, but kept when the turn goes back to the queue
	committed  bool
	createdAt  time.Time
	requeuedAt time.Time // when a committed turn went back to the queue (lease expired or released); zero while held
	answeredAt time.Time
	orphanedAt time.Time
	reply      *Reply
	delivered  bool         // the model port wrote reply to ARTEX
	lost       bool         // answered, but the connection dropped before delivery (at orphanedAt)
	delta      *delta.Delta // the change since the previous turn, computed once
	reason     string

	// What applies without a brain_route override, so that removing one can
	// re-route a turn that is already waiting.
	defaultRoute    string
	defaultOnAbsent string

	conn    *conn // ARTEX's current connection for the turn
	sigSent bool
}

// conn is one ARTEX connection waiting on a turn. An identical retry opens a
// new one for the same turn; from then on the old one neither receives the
// turn's signal nor can orphan it.
type conn struct {
	sig chan Signal // buffered: the one terminal action
}

func newConn() *conn { return &conn{sig: make(chan Signal, 1)} }

func (c *conn) send(sig Signal) {
	select {
	case c.sig <- sig:
	default:
	}
}

type sessionState struct {
	id          string
	parsed      session.ID
	role        core.Role
	taskID      int64
	intentID    int64
	intentTitle string
	route       string
	chain       *delta.Chain
	lease       *leaseState
	ended       *endedLease // the last lease the broker ended itself
	turn        *turn
	seqCounter  int
	lastAnswer  *delta.Answer
	lastCalls   []ToolCall
	answeredAt  time.Time
	shownSeq    int // highest turn seq whose view an agent has received
	lastSeen    time.Time
	ch          chan struct{}

	// pinned: brain_release(to=upstream) handed the session to the upstream
	// for good; the model port sends its later turns straight there.
	pinned   bool
	pinnedAt time.Time
}

// New builds a Broker and starts its janitor. Call Close to stop it.
//
// The core.Recorder argument is not used: the broker writes no audit records
// of its own (the model port records turns, the MCP layer records tool-call
// decisions). It stays in the signature so callers written against the
// published API keep compiling.
func New(access core.Access, resolver core.TaskResolver, store core.RouteStore, _ core.Recorder, opts Options) *Broker {
	opts.withDefaults()
	b := &Broker{
		opts:        opts,
		access:      access,
		resolver:    resolver,
		store:       store,
		val:         validate.New(),
		sessions:    make(map[string]*sessionState),
		routes:      make(map[int64]map[core.Role]core.RouteOverride),
		attach:      make(map[string][]attachment),
		creating:    make(map[string]int),
		gen:         make(chan struct{}),
		quit:        make(chan struct{}),
		janitorDone: make(chan struct{}),
	}
	go b.janitor()
	return b
}

// Close stops the janitor and waits for it to exit.
func (b *Broker) Close() {
	close(b.quit)
	<-b.janitorDone
}

// Load reads persisted route overrides into memory. Call once at startup.
func (b *Broker) Load(ctx context.Context) error {
	if b.store == nil {
		return nil
	}
	rs, err := b.store.LoadRoutes(ctx)
	if err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, r := range rs {
		b.setRouteMemLocked(r)
	}
	return nil
}

func (b *Broker) now() time.Time { return b.opts.Now() }

// bump closes and replaces the global generation channel, waking all waiters.
// Must be called with the lock held.
func (b *Broker) bump() {
	close(b.gen)
	b.gen = make(chan struct{})
}

// bumpSession wakes waiters on one session and all global waiters.
func (b *Broker) bumpSession(s *sessionState) {
	close(s.ch)
	s.ch = make(chan struct{})
	b.bump()
}

func (b *Broker) janitor() {
	defer close(b.janitorDone)
	t := time.NewTicker(b.opts.JanitorInterval)
	defer t.Stop()
	for {
		select {
		case <-b.quit:
			return
		case <-t.C:
			b.sweep()
		}
	}
}

func (b *Broker) sweep() {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	for _, s := range b.sessions {
		changed := b.expireLeaseLocked(s, now)
		if b.fallBackLocked(s, now) {
			changed = true
		}
		if s.turn != nil && s.turn.state == tsOrphaned && now.Sub(s.turn.orphanedAt) >= b.opts.OrphanGrace {
			b.cancelTurnLocked(s, s.turn, "ARTEX disconnected and did not retry")
			changed = true
		}
		if t := s.turn; t != nil && t.state == tsAnswered && t.lost && now.Sub(t.orphanedAt) >= b.opts.OrphanGrace {
			// The reply never reached ARTEX: nothing runs and nothing follows.
			t.state = tsCancelled
			t.reason = "ARTEX disconnected before it received your reply and did not retry"
			s.lastAnswer, s.lastCalls = nil, nil
			changed = true
		}
		if changed {
			b.bumpSession(s) // its holder may be waiting in brain_wait
		}
		// Prune dead sessions with no live turn and no lease, untouched for a
		// while. This is also how a pinned session is forgotten: the model
		// port touches it on every turn it sends upstream.
		if s.turn != nil && !isLive(s.turn.state) && s.lease == nil &&
			now.Sub(s.lastSeen) > 10*b.opts.LeaseTTL {
			delete(b.sessions, s.id)
		}
	}
	// prune old attachments
	b.pruneAttachLocked(now)
}

// live reports whether the lease still holds: not expired, or its holder is
// waiting.
func (l *leaseState) live(now time.Time) bool {
	return l != nil && (l.waiters > 0 || now.Before(l.expires))
}

// endLeaseLocked drops the lease for a reason its holder hears on its next
// brain_reply or brain_wait.
func (b *Broker) endLeaseLocked(s *sessionState, reason string) {
	if s.lease == nil {
		return
	}
	s.ended = &endedLease{id: s.lease.id, principal: s.lease.principal, reason: reason}
	s.lease = nil
}

// endedLocked is the answer to a call with a lease the broker ended itself.
func (b *Broker) endedLocked(p core.Principal, s *sessionState, leaseID string) (WaitResult, bool) {
	if e := s.ended; e != nil && e.id == leaseID && e.principal == p.ID {
		return WaitResult{Kind: "cancelled", Reason: e.reason}, true
	}
	return WaitResult{}, false
}

// expireLeaseLocked clears a lease that ran out, or whose holder may no longer
// serve the session (its grant was revoked, or the session's route now names
// another agent), and returns its claimed turn to the queue. Returns true if
// anything changed. A lease whose holder is inside brain_wait or brain_reply's
// wait does not run out: that call renews it when it returns.
func (b *Broker) expireLeaseLocked(s *sessionState, now time.Time) bool {
	if s.lease == nil {
		return false
	}
	if b.principalEligibleLocked(s.lease.principal, s.taskID, labelOf(s.route)) &&
		(s.lease.waiters > 0 || !now.After(s.lease.expires)) {
		return false
	}
	s.lease = nil
	if s.turn != nil && s.turn.state == tsClaimed {
		s.turn.state = tsPending
		s.turn.claimedBy = ""
		s.turn.requeuedAt = now
	}
	return true
}

// fallBackLocked applies on_absent to a committed turn that went back to the
// queue (its lease expired, or its holder released it to the queue) and that
// no agent claimed again within attach_timeout (plan §6.3 "Expiry"). The
// stream is open, so upstream copies the upstream answer into it and fail
// aborts it; wait keeps the turn claimable. Returns true if anything changed.
func (b *Broker) fallBackLocked(s *sessionState, now time.Time) bool {
	t := s.turn
	if t == nil || t.state != tsPending || !t.committed || t.requeuedAt.IsZero() ||
		now.Sub(t.requeuedAt) < b.opts.AttachTimeout {
		return false
	}
	if t.onAbsent == core.AbsentWait {
		return false // requeuedAt stays: brain_route may change on_absent later
	}
	t.requeuedAt = time.Time{}
	switch t.onAbsent {
	case core.AbsentUpstream:
		t.state = tsUpstreamed
		b.sendSignalLocked(t, Signal{Kind: SigUpstream})
	default: // fail (and any unexpected value)
		b.cancelTurnLocked(s, t, "on_absent=fail: no agent claimed the turn again within attach_timeout")
	}
	return true
}

// presentLocked returns the polls that say p is around: those of the last
// attach_window. An agent that holds a live lease is around too, busy between
// calls rather than gone, and its latest polls say what it serves.
func (b *Broker) presentLocked(pid string, now time.Time) []attachment {
	polls := b.attach[pid]
	since := now
	if len(polls) > 0 && b.holdsAnyLeaseLocked(pid, now) {
		since = polls[0].at
		for _, a := range polls {
			if a.at.After(since) {
				since = a.at
			}
		}
	}
	var out []attachment
	for _, a := range polls {
		if since.Sub(a.at) <= b.opts.AttachWindow {
			out = append(out, a)
		}
	}
	return out
}

func (b *Broker) holdsAnyLeaseLocked(pid string, now time.Time) bool {
	for _, s := range b.sessions {
		if s.lease.live(now) && s.lease.principal == pid {
			return true
		}
	}
	return false
}

func (b *Broker) pruneAttachLocked(now time.Time) {
	for pid := range b.attach {
		if keep := b.presentLocked(pid, now); len(keep) > 0 {
			b.attach[pid] = keep
		} else {
			delete(b.attach, pid)
		}
	}
}

func (b *Broker) cancelTurnLocked(s *sessionState, t *turn, reason string) {
	if t.state == tsCancelled || t.state == tsUpstreamed || t.state == tsAnswered {
		return
	}
	t.state = tsCancelled
	t.reason = reason
	b.sendSignalLocked(t, Signal{Kind: SigAbort})
}

func (b *Broker) sendSignalLocked(t *turn, sig Signal) {
	if t.sigSent {
		return
	}
	t.sigSent = true
	t.conn.send(sig)
}

func (b *Broker) refreshLeaseLocked(s *sessionState) {
	if s.lease != nil {
		s.lease.expires = b.now().Add(b.opts.LeaseTTL)
	}
}

// resultOverhead is what the MCP layer may add around a view (brain_claim's
// LEASE line, for one) and still stay within its result cap.
const resultOverhead = 256

// readFooter covers the continuation pointer brain_read adds after a page.
const readFooter = 120

// viewBudget is the most bytes a view may take: min(view_chars, result cap -
// overhead), so a view is never cut by the MCP layer's cap.
func (b *Broker) viewBudget() int {
	n := min(b.opts.ViewChars, b.opts.ResultCap-resultOverhead)
	return max(n, b.opts.ResultCap/2)
}

func (b *Broker) budget() delta.Budget {
	n := b.viewBudget()
	return delta.Budget{PerMessage: n, History: n, Total: n}
}

func randHex(n int) string {
	buf := make([]byte, n)
	_, _ = rand.Read(buf)
	return hex.EncodeToString(buf)
}

// --- Model-port registration path -----------------------------------------

// RegisterReq describes a turn arriving on an agent route.
type RegisterReq struct {
	Session     session.ID
	TaskID      int64
	Route       string // "agent" | "agent:<label>"
	OnAbsent    string // upstream | wait | fail
	Request     *oai.Request
	ReqHash     string
	IntentTitle string

	// DefaultRoute and DefaultOnAbsent are what applies to this request
	// without a brain_route override ("" = keep Route and OnAbsent when an
	// override is removed). DefaultRoute may be "upstream".
	DefaultRoute    string
	DefaultOnAbsent string
}

// Signal is the terminal stream action the model port receives after commit.
type Signal struct {
	Kind  SignalKind
	Reply *Reply
}

// SignalKind enumerates post-commit actions.
type SignalKind int

const (
	// SigReply: stream Reply to ARTEX.
	SigReply SignalKind = iota
	// SigUpstream: copy the upstream SSE body into the open stream.
	SigUpstream
	// SigAbort: abort the connection (panic(http.ErrAbortHandler)).
	SigAbort
)

// Disposition tells the model port what to do before streaming.
type Disposition int

const (
	// DispStream: an agent claimed (or on_absent=wait committed); commit headers
	// and read Signals().
	DispStream Disposition = iota
	// DispUpstream: on_absent=upstream (or uncommitted release); passthrough.
	DispUpstream
	// DispFail: on_absent=fail; answer 503.
	DispFail
	// DispCancelled: ARTEX disconnected before commit.
	DispCancelled
)

// Pending is the model port's handle on a registered turn: one connection's.
type Pending struct {
	b    *Broker
	sess *sessionState
	turn *turn
	conn *conn
}

// Seq is the turn's sequence number within its session.
func (p *Pending) Seq() int { return p.turn.seq }

// Signals is the channel delivering the one terminal action after commit.
func (p *Pending) Signals() <-chan Signal { return p.conn.sig }

// Request returns the decoded request backing this turn (for upstream handoff).
func (p *Pending) Request() *oai.Request { return p.turn.req }

// ClaimedBy returns the principal id that holds the turn, answered it, or held
// it last before it went back to the queue; "" if no agent ever claimed it. A
// turn can change hands while its stream is open.
func (p *Pending) ClaimedBy() string {
	p.b.mu.Lock()
	defer p.b.mu.Unlock()
	return p.turn.lastHolder
}

// Register registers (or dedups to) a pending turn for a session.
func (b *Broker) Register(rr RegisterReq) *Pending {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	s := b.sessions[rr.Session.Raw]
	if s == nil {
		s = &sessionState{
			id:          rr.Session.Raw,
			parsed:      rr.Session,
			role:        rr.Session.Role,
			taskID:      rr.TaskID,
			intentID:    rr.Session.IntentID,
			intentTitle: rr.IntentTitle,
			route:       rr.Route,
			chain:       &delta.Chain{},
			ch:          make(chan struct{}),
			lastSeen:    now,
		}
		b.sessions[s.id] = s
	}
	s.route = rr.Route
	s.taskID = rr.TaskID
	if rr.IntentTitle != "" {
		s.intentTitle = rr.IntentTitle
	}
	s.lastSeen = now
	b.expireLeaseLocked(s, now)

	// Dedup: an identical request for the live turn, or for one whose reply
	// has not reached ARTEX yet, re-binds to it.
	if t := s.turn; t != nil && t.reqHash == rr.ReqHash &&
		(isLive(t.state) || t.state == tsAnswered && !t.delivered) {
		return b.rebindLocked(s, t, now)
	}

	// A turn that ended without a reply ended its holder's serving too: the
	// session's next turn is offered to every eligible agent, not kept for a
	// holder that has gone back to brain_next.
	if s.turn != nil && s.turn.state == tsCancelled {
		b.endLeaseLocked(s, s.turn.reason)
	}

	// One live turn per session: a different request cancels the old one.
	if s.turn != nil && isLive(s.turn.state) {
		b.opts.Logger.Warn("broker: superseding live turn", "session", s.id)
		b.cancelTurnLocked(s, s.turn, "superseded by a newer request")
	}

	s.seqCounter++
	t := &turn{
		id:        "t_" + randHex(6),
		seq:       s.seqCounter,
		reqHash:   rr.ReqHash,
		req:       rr.Request,
		tools:     rr.Request.Tools,
		onAbsent:  rr.OnAbsent,
		state:     tsPending,
		createdAt: now,
		conn:      newConn(),

		defaultRoute:    rr.DefaultRoute,
		defaultOnAbsent: rr.DefaultOnAbsent,
	}
	s.turn = t
	if s.pinned {
		// Released to the upstream for good (a turn that raced the model
		// port's pin check): never offered to agents.
		t.state = tsUpstreamed
	} else if s.lease.live(now) {
		// Leased session: claim immediately so headers commit at once.
		t.state = tsClaimed
		t.claimedBy, t.lastHolder = s.lease.principal, s.lease.principal
		t.committed = true
	}
	b.bumpSession(s)
	return &Pending{b: b, sess: s, turn: t, conn: t.conn}
}

// rebindLocked moves turn t to the new connection of an identical retry. The
// old connection, if it is still open, is aborted. A reply that did not reach
// ARTEX goes out on the new one.
func (b *Broker) rebindLocked(s *sessionState, t *turn, now time.Time) *Pending {
	t.conn.send(Signal{Kind: SigAbort})
	t.conn = newConn()
	switch t.state {
	case tsAnswered:
		t.lost = false
		t.conn.send(Signal{Kind: SigReply, Reply: t.reply})
	case tsOrphaned:
		switch {
		case !t.committed:
			t.state = tsPending
		case s.lease.live(now) && s.lease.principal == t.claimedBy:
			t.state = tsClaimed
		default:
			// Its holder is gone, or it never had one: back to the queue,
			// where on_absent bounds the wait again.
			t.state = tsPending
			t.claimedBy = ""
			t.requeuedAt = now
		}
	}
	b.bumpSession(s)
	return &Pending{b: b, sess: s, turn: t, conn: t.conn}
}

// NoteUpstream records that the model port sent a request of the session to
// the upstream (the role was re-routed): whatever the broker still holds for
// the session is over, and its holder is told so instead of waiting for a turn
// that will not come.
func (b *Broker) NoteUpstream(sessionID string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.sessions[sessionID]
	if s == nil || s.pinned {
		return
	}
	live := s.turn != nil && isLive(s.turn.state)
	if s.lease == nil && !live {
		return
	}
	if live {
		b.cancelTurnLocked(s, s.turn, "superseded: ARTEX sent the session's next request to the upstream")
	}
	b.endLeaseLocked(s, "this session's turns now go to the upstream provider, not to an agent")
	b.bumpSession(s)
}

// AwaitClaim blocks until the turn is ready to stream, should passthrough
// upstream, should 503, or was cancelled. It implements the attach check and
// header-commit policy (plan §6.2). ctx is ARTEX's request context.
func (p *Pending) AwaitClaim(ctx context.Context) Disposition {
	b := p.b
	b.mu.Lock()
	if d, done := p.settledLocked(); done {
		b.mu.Unlock()
		return d
	}
	onAbsent := p.turn.onAbsent
	attached := b.attachedLocked(p.sess, p.turn)
	createdAt := p.turn.createdAt
	b.mu.Unlock()

	attachDeadline := createdAt.Add(b.opts.AttachTimeout)
	headerDeadline := createdAt.Add(b.opts.HeaderDeadline)

	if !attached && onAbsent != core.AbsentWait {
		return p.applyOnAbsent(onAbsent)
	}

	for {
		b.mu.Lock()
		if d, done := p.settledLocked(); done {
			b.mu.Unlock()
			return d
		}
		onAbsent = p.turn.onAbsent // brain_route may have changed it
		stillOK := onAbsent == core.AbsentWait || b.stillEligibleLocked(p.sess)
		gen := b.gen
		sch := p.sess.ch
		changed := b.access.Changed()
		b.mu.Unlock()

		now := b.now()
		if !stillOK {
			return p.applyOnAbsent(onAbsent)
		}
		if now.After(attachDeadline) {
			if onAbsent != core.AbsentWait {
				return p.applyOnAbsent(onAbsent)
			}
			if now.After(headerDeadline) {
				return p.commitUnclaimed()
			}
		}
		wake := attachDeadline
		if onAbsent == core.AbsentWait && now.After(attachDeadline) {
			wake = headerDeadline
		}
		d := wake.Sub(now)
		if d <= 0 {
			d = time.Millisecond
		}
		timer := time.NewTimer(d)
		select {
		case <-ctx.Done():
			timer.Stop()
			p.Orphan()
			return DispCancelled
		case <-gen:
			timer.Stop()
		case <-sch:
			timer.Stop()
		case <-changed:
			timer.Stop()
		case <-timer.C:
		}
	}
}

// settledLocked reports what this connection does when the wait is over.
func (p *Pending) settledLocked() (d Disposition, done bool) {
	switch t := p.turn; {
	case t.conn != p.conn: // an identical retry took the turn over
		return DispCancelled, true
	case t.committed:
		return DispStream, true
	case t.state == tsCancelled:
		return DispCancelled, true
	case t.state == tsUpstreamed:
		return DispUpstream, true
	}
	return 0, false
}

func (p *Pending) applyOnAbsent(onAbsent string) Disposition {
	b := p.b
	b.mu.Lock()
	defer b.mu.Unlock()
	if d, done := p.settledLocked(); done {
		return d
	}
	t := p.turn
	switch onAbsent {
	case core.AbsentUpstream:
		t.state = tsUpstreamed
		b.bumpSession(p.sess)
		return DispUpstream
	default: // fail (and any unexpected value)
		t.state = tsCancelled
		t.reason = "on_absent=fail: no agent for the task/role"
		b.bumpSession(p.sess)
		return DispFail
	}
}

// commitUnclaimed marks an on_absent=wait turn committed at the header deadline;
// it stays claimable so a late agent can still answer into the open stream.
func (p *Pending) commitUnclaimed() Disposition {
	b := p.b
	b.mu.Lock()
	defer b.mu.Unlock()
	if d, done := p.settledLocked(); done {
		return d
	}
	if p.turn.state == tsPending {
		p.turn.committed = true
		p.turn.requeuedAt = b.now() // on_absent applies from here if brain_route changes it
	}
	return DispStream
}

// Orphan marks the turn orphaned (ARTEX's context was cancelled). The janitor
// cancels it after the orphan grace unless an identical retry revives it. An
// answered turn whose reply had not reached ARTEX is kept for a retry the same
// way. It does nothing once a retry took the turn over.
func (p *Pending) Orphan() {
	b := p.b
	b.mu.Lock()
	defer b.mu.Unlock()
	t := p.turn
	switch {
	case t.conn != p.conn:
		return
	case t.state == tsClaimed || t.state == tsPending:
		t.state = tsOrphaned
	case t.state == tsAnswered && !t.delivered && !t.lost:
		t.lost = true
	default:
		return
	}
	t.orphanedAt = b.now()
	b.bumpSession(p.sess)
}

// Delivered tells the broker the reply was written to ARTEX in full. Until
// then an identical retry gets the same reply again.
func (p *Pending) Delivered() {
	p.b.mu.Lock()
	defer p.b.mu.Unlock()
	if p.turn.state == tsAnswered && p.turn.conn == p.conn {
		p.turn.delivered = true
		p.turn.lost = false
	}
}

// attachedLocked reports whether some eligible principal is around to claim this
// turn (presentLocked), or a task creation is in flight.
func (b *Broker) attachedLocked(s *sessionState, t *turn) bool {
	for _, n := range b.creating {
		if n > 0 {
			return true
		}
	}
	now := b.now()
	label := labelOf(s.route)
	for pid := range b.attach {
		if !b.principalEligibleLocked(pid, s.taskID, label) {
			continue
		}
		for _, a := range b.presentLocked(pid, now) {
			if a.wants(s.taskID, s.role) {
				return true
			}
		}
	}
	return false
}

// stillEligibleLocked re-checks, for a label route, that the named principal
// still holds the grant; for an unlabelled agent route it cannot enumerate
// principals and returns true (attach_timeout bounds the wait).
func (b *Broker) stillEligibleLocked(s *sessionState) bool {
	label := labelOf(s.route)
	if label == "" {
		return true
	}
	p, ok := b.access.PrincipalByLabel(label)
	if !ok {
		return false
	}
	return b.access.Has(p.ID, s.taskID, core.GrantSession)
}

func (b *Broker) principalEligibleLocked(pid string, taskID int64, label string) bool {
	if !b.access.Has(pid, taskID, core.GrantSession) {
		return false
	}
	if label != "" {
		p, ok := b.access.Principal(pid)
		if !ok || p.Label != label {
			return false
		}
	}
	return true
}

func labelOf(route string) string {
	const pfx = core.RouteAgentPrefix
	if len(route) > len(pfx) && route[:len(pfx)] == pfx {
		return route[len(pfx):]
	}
	return ""
}
