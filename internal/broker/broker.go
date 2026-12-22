package broker

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"log/slog"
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
	attach   []attachment
	creating map[string]int

	gen         chan struct{}
	quit        chan struct{}
	janitorDone chan struct{}
}

type attachment struct {
	principal string
	taskID    int64 // 0 = unfiltered
	roles     []core.Role
	at        time.Time
}

type leaseState struct {
	id        string
	principal string
	expires   time.Time
	seen      int // seq of the turn last shown to the holder (claim, delta view or brain_read)
	waiters   int // brain_wait/brain_reply calls of the holder now waiting; the lease does not expire meanwhile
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
	claimedBy  string
	committed  bool
	createdAt  time.Time
	requeuedAt time.Time // when a committed turn went back to the queue (lease expired or released); zero while held
	answeredAt time.Time
	orphanedAt time.Time
	reply      *Reply
	delta      *delta.Delta // the change since the previous turn, computed once
	reason     string

	claimedCh     chan struct{}
	claimedClosed bool
	sigCh         chan Signal
	sigSent       bool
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
	changed := false
	for _, s := range b.sessions {
		if b.expireLeaseLocked(s, now) {
			changed = true
		}
		if b.fallBackLocked(s, now) {
			changed = true
		}
		if s.turn != nil && s.turn.state == tsOrphaned && now.Sub(s.turn.orphanedAt) >= b.opts.OrphanGrace {
			b.cancelTurnLocked(s, s.turn, "ARTEX disconnected and did not retry")
			changed = true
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
	if changed {
		b.bump()
	}
}

// live reports whether the lease still holds: not expired, or its holder is
// waiting.
func (l *leaseState) live(now time.Time) bool {
	return l != nil && (l.waiters > 0 || now.Before(l.expires))
}

// expireLeaseLocked clears an expired lease and returns its claimed turn to the
// queue. Returns true if anything changed. A lease whose holder is inside
// brain_wait or brain_reply's wait does not expire: that call renews it when it
// returns.
func (b *Broker) expireLeaseLocked(s *sessionState, now time.Time) bool {
	if s.lease == nil || s.lease.waiters > 0 || !now.After(s.lease.expires) {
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
	t.requeuedAt = time.Time{}
	switch t.onAbsent {
	case core.AbsentWait:
		return false
	case core.AbsentUpstream:
		t.state = tsUpstreamed
		b.sendSignalLocked(t, Signal{Kind: SigUpstream})
	default: // fail (and any unexpected value)
		b.cancelTurnLocked(s, t, "on_absent=fail: no agent claimed the turn again within attach_timeout")
	}
	return true
}

func (b *Broker) pruneAttachLocked(now time.Time) {
	keep := b.attach[:0]
	for _, a := range b.attach {
		if now.Sub(a.at) <= 2*b.opts.AttachWindow {
			keep = append(keep, a)
		}
	}
	b.attach = keep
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
	select {
	case t.sigCh <- sig:
	default:
	}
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

// Pending is the model port's handle on a registered turn.
type Pending struct {
	b    *Broker
	sess *sessionState
	turn *turn
}

// Seq is the turn's sequence number within its session.
func (p *Pending) Seq() int { return p.turn.seq }

// Signals is the channel delivering the one terminal action after commit.
func (p *Pending) Signals() <-chan Signal { return p.turn.sigCh }

// Request returns the decoded request backing this turn (for upstream handoff).
func (p *Pending) Request() *oai.Request { return p.turn.req }

// ClaimedBy returns the principal id that claimed the turn, or "" if unclaimed.
func (p *Pending) ClaimedBy() string {
	p.b.mu.Lock()
	defer p.b.mu.Unlock()
	return p.turn.claimedBy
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

	// Dedup: an identical request for the live turn re-binds to it.
	if s.turn != nil && s.turn.reqHash == rr.ReqHash && isLive(s.turn.state) {
		t := s.turn
		if t.state == tsOrphaned {
			// A retry during the orphan grace revives the turn.
			if t.committed {
				t.state = tsClaimed
			} else {
				t.state = tsPending
			}
			b.bumpSession(s)
		}
		return &Pending{b: b, sess: s, turn: t}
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
		claimedCh: make(chan struct{}),
		sigCh:     make(chan Signal, 1),
	}
	s.turn = t
	if s.pinned {
		// Released to the upstream for good (a turn that raced the model
		// port's pin check): never offered to agents.
		t.state = tsUpstreamed
	} else if s.lease.live(now) {
		// Leased session: claim immediately so headers commit at once.
		t.state = tsClaimed
		t.claimedBy = s.lease.principal
		t.committed = true
		b.closeClaimedLocked(t)
	}
	b.bumpSession(s)
	return &Pending{b: b, sess: s, turn: t}
}

func (b *Broker) closeClaimedLocked(t *turn) {
	if !t.claimedClosed {
		t.claimedClosed = true
		close(t.claimedCh)
	}
}

// AwaitClaim blocks until the turn is ready to stream, should passthrough
// upstream, should 503, or was cancelled. It implements the attach check and
// header-commit policy (plan §6.2). ctx is ARTEX's request context.
func (p *Pending) AwaitClaim(ctx context.Context) Disposition {
	b := p.b
	b.mu.Lock()
	if p.turn.committed {
		b.mu.Unlock()
		return DispStream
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
		if p.turn.committed {
			b.mu.Unlock()
			return DispStream
		}
		switch p.turn.state {
		case tsCancelled:
			b.mu.Unlock()
			return DispCancelled
		case tsUpstreamed:
			b.mu.Unlock()
			return DispUpstream
		}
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

func (p *Pending) applyOnAbsent(onAbsent string) Disposition {
	b := p.b
	b.mu.Lock()
	defer b.mu.Unlock()
	t := p.turn
	if t.committed {
		return DispStream
	}
	switch t.state {
	case tsCancelled:
		return DispCancelled
	case tsUpstreamed:
		return DispUpstream
	}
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
	if p.turn.state == tsPending {
		p.turn.committed = true
		b.closeClaimedLocked(p.turn)
	}
	return DispStream
}

// Orphan marks the turn orphaned (ARTEX's context was cancelled). The janitor
// cancels it after the orphan grace unless an identical retry revives it.
func (p *Pending) Orphan() {
	b := p.b
	b.mu.Lock()
	defer b.mu.Unlock()
	t := p.turn
	if t.state == tsClaimed || t.state == tsPending {
		t.state = tsOrphaned
		t.orphanedAt = b.now()
		b.bumpSession(p.sess)
	}
}

// attachedLocked reports whether some eligible principal is around to claim this
// turn: a recent brain_next poll from an eligible principal, or a task creation
// in flight.
func (b *Broker) attachedLocked(s *sessionState, t *turn) bool {
	for _, n := range b.creating {
		if n > 0 {
			return true
		}
	}
	now := b.now()
	label := labelOf(s.route)
	for _, a := range b.attach {
		if now.Sub(a.at) > b.opts.AttachWindow {
			continue
		}
		if a.taskID != 0 && a.taskID != s.taskID {
			continue
		}
		if len(a.roles) > 0 && !containsRole(a.roles, s.role) {
			continue
		}
		if b.principalEligibleLocked(a.principal, s.taskID, label) {
			return true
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

func containsRole(rs []core.Role, r core.Role) bool {
	for _, x := range rs {
		if x == r {
			return true
		}
	}
	return false
}
