package broker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"artex-mcp/internal/core"
	"artex-mcp/internal/delta"
	"artex-mcp/internal/oai"
	"artex-mcp/internal/validate"
)

// ToolCall is one tool call (name + raw JSON-string arguments). On a reply the
// ID is assigned by the broker; InFlight returns assigned ids.
type ToolCall struct {
	ID        string
	Name      string
	Arguments string
}

// Reply is an agent's answer to a turn.
type Reply struct {
	Text      string
	Rationale string
	ToolCalls []ToolCall
	Force     bool
}

// WaitResult is what Reply/Wait return once a turn resolves.
type WaitResult struct {
	Kind     string        // "delta" | "running" | "ended" | "cancelled"; Answer: "delivered" | "cancelled"
	Text     string        // the next view (Kind == "delta")
	Repeat   bool          // Kind == "delta": the holder has seen this turn, and ARTEX still waits for its reply
	Reason   string        // cancellation reason (Kind == "cancelled"); the lease is over
	InFlight []ToolCall    // tool calls ARTEX is executing (Kind == "running")
	Since    time.Duration // time since the last reply (Kind == "running")
	Waiting  int           // other sessions the agent may serve that wait for one ("delta", "running")
}

// waitingAfter is how long a session waits before a holder busy elsewhere is
// told of it: an agent polling brain_next takes it sooner than that.
const waitingAfter = 10 * time.Second

// Filter narrows brain_next.
type Filter struct {
	TaskID int64
	Roles  []core.Role
}

// SessionSummary describes one claimable session for brain_next.
type SessionSummary struct {
	Session     string
	Role        core.Role
	TaskID      int64
	IntentID    int64
	Summary     string
	WaitingSecs int
	Route       string
}

var (
	errUnknownSession = errors.New("unknown session; call brain_next to find claimable sessions")
	errNoTurn         = errors.New("no open turn for this session; call brain_next")
	errLease          = errors.New("lease expired or not yours: call brain_claim again")
	errDenied         = errors.New("access denied: you do not hold session access on this task")
)

// turnChangedError refuses a reply written for a turn other than the session's
// pending one. Nothing reaches ARTEX.
func turnChangedError(now, seen int) error {
	return fmt.Errorf("turn changed: the pending turn is now turn %d and you last saw turn %d; call brain_wait or brain_read to see it, then reply (nothing was sent to ARTEX)", now, seen)
}

// authLocked expires a stale lease then checks session-grant and label access.
func (b *Broker) authLocked(p core.Principal, s *sessionState) error {
	b.expireLeaseLocked(s, b.now())
	if !b.access.Has(p.ID, s.taskID, core.GrantSession) {
		return errDenied
	}
	if label := labelOf(s.route); label != "" && p.Label != label {
		return fmt.Errorf("access denied: this session is addressed to agent %q", label)
	}
	return nil
}

func (b *Broker) holdsLeaseLocked(p core.Principal, s *sessionState, leaseID string) error {
	if s.lease == nil || s.lease.id != leaseID || s.lease.principal != p.ID {
		return errLease
	}
	return nil
}

func (b *Broker) capWait(wait time.Duration) time.Duration {
	if wait < 0 {
		return 0
	}
	if wait > b.opts.MaxWait {
		return b.opts.MaxWait
	}
	return wait
}

// Next records attachment and returns up to 10 claimable sessions the principal
// may serve, long-polling up to wait.
func (b *Broker) Next(ctx context.Context, p core.Principal, f Filter, wait time.Duration) ([]SessionSummary, error) {
	wait = b.capWait(wait)
	b.mu.Lock()
	b.recordAttachmentLocked(p, f)
	b.bump()
	b.mu.Unlock()

	deadline := b.now().Add(wait)
	for {
		b.mu.Lock()
		sums := b.claimableForLocked(p, f)
		gen := b.gen
		b.mu.Unlock()

		if len(sums) > 0 || !b.now().Before(deadline) {
			return sums, nil
		}
		d := deadline.Sub(b.now())
		if d <= 0 {
			return sums, nil
		}
		timer := time.NewTimer(d)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-gen:
			timer.Stop()
		case <-timer.C:
			timer.Stop()
			b.mu.Lock()
			sums := b.claimableForLocked(p, f)
			b.mu.Unlock()
			return sums, nil
		}
	}
}

func (b *Broker) recordAttachmentLocked(p core.Principal, f Filter) {
	now := b.now()
	polls := slices.DeleteFunc(b.attach[p.ID], func(a attachment) bool {
		return a.taskID == f.TaskID && slices.Equal(a.roles, f.Roles)
	})
	b.attach[p.ID] = append(polls, attachment{taskID: f.TaskID, roles: slices.Clone(f.Roles), at: now})
	b.pruneAttachLocked(now)
}

// claimableForLocked lists the claimable sessions p may serve: the 10 that
// have waited longest, longest first, ties by session id. All of them are
// sorted before the cut, so the order of b.sessions (a map) never decides
// which sessions an agent sees.
func (b *Broker) claimableForLocked(p core.Principal, f Filter) []SessionSummary {
	const limit = 10
	now := b.now()
	type candidate struct {
		sum     SessionSummary
		created time.Time
	}
	var cands []candidate
	for _, s := range b.sessions {
		b.expireLeaseLocked(s, now)
		t := s.turn
		if t == nil || t.state != tsPending {
			continue
		}
		if s.lease.live(now) {
			continue // leased: not claimable by brain_next
		}
		if f.TaskID != 0 && f.TaskID != s.taskID {
			continue
		}
		if len(f.Roles) > 0 && !slices.Contains(f.Roles, s.role) {
			continue
		}
		if b.authLocked(p, s) != nil {
			continue
		}
		cands = append(cands, candidate{SessionSummary{
			Session:     s.id,
			Role:        s.role,
			TaskID:      s.taskID,
			IntentID:    s.intentID,
			Summary:     summaryOf(s),
			WaitingSecs: int(now.Sub(t.createdAt) / time.Second),
			Route:       s.route,
		}, t.createdAt})
	}
	sort.Slice(cands, func(i, j int) bool {
		if !cands[i].created.Equal(cands[j].created) {
			return cands[i].created.Before(cands[j].created)
		}
		return cands[i].sum.Session < cands[j].sum.Session
	})
	var out []SessionSummary
	for _, c := range cands[:min(len(cands), limit)] {
		out = append(out, c.sum)
	}
	return out
}

// waitingForLocked counts the sessions p could claim that have waited for an
// agent longer than waitingAfter.
func (b *Broker) waitingForLocked(p core.Principal) int {
	n := 0
	for _, su := range b.claimableForLocked(p, Filter{}) {
		if time.Duration(su.WaitingSecs)*time.Second >= waitingAfter {
			n++
		}
	}
	return n
}

func summaryOf(s *sessionState) string {
	if s.intentTitle != "" {
		return s.intentTitle
	}
	return string(s.role)
}

// Claim takes a lease on a session and returns the claim view.
func (b *Broker) Claim(ctx context.Context, p core.Principal, sessionID string) (leaseID string, expiry time.Time, view string, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.sessions[sessionID]
	if s == nil {
		return "", time.Time{}, "", errUnknownSession
	}
	if err := b.authLocked(p, s); err != nil {
		return "", time.Time{}, "", err
	}
	now := b.now()
	t := s.turn
	if t == nil || t.state != tsPending {
		return "", time.Time{}, "", errNoTurn
	}
	if s.lease.live(now) && s.lease.principal != p.ID {
		return "", time.Time{}, "", errors.New("session is leased by another agent; try brain_next for others")
	}
	s.lease = &leaseState{id: "L" + randHex(8), principal: p.ID, expires: now.Add(b.opts.LeaseTTL), seen: t.seq}
	t.state = tsClaimed
	t.claimedBy, t.lastHolder = p.ID, p.ID
	t.committed = true
	t.requeuedAt = time.Time{}
	if len(b.attach[p.ID]) == 0 { // claimed without brain_next: around for this task
		b.recordAttachmentLocked(p, Filter{TaskID: s.taskID})
	}
	// A new holder gets the whole picture (rules, system prompt, tools,
	// history, pending), whoever saw earlier turns of the session.
	b.deltaLocked(s, t)
	view = delta.ClaimView(b.opts.ServingRules, b.sessionInfoLocked(s, t), t.req, b.budget())
	b.bumpSession(s)
	return s.lease.id, s.lease.expires, view, nil
}

// deltaLocked advances the session's delta chain to t, once per turn, records
// that t has been shown, and returns t's delta.
func (b *Broker) deltaLocked(s *sessionState, t *turn) *delta.Delta {
	if t.delta == nil {
		t.delta = s.chain.Next(t.req, s.lastAnswer)
	}
	if t.seq > s.shownSeq {
		s.shownSeq = t.seq
	}
	return t.delta
}

// holderLocked returns the lease when p holds it.
func holderLocked(p core.Principal, s *sessionState) *leaseState {
	if s.lease != nil && s.lease.principal == p.ID {
		return s.lease
	}
	return nil
}

func (b *Broker) sessionInfoLocked(s *sessionState, t *turn) delta.SessionInfo {
	var leaseID string
	var exp time.Duration
	if s.lease != nil {
		leaseID = s.lease.id
		exp = s.lease.expires.Sub(b.now())
	}
	return delta.SessionInfo{
		Session:        s.id,
		Role:           s.role,
		TaskID:         s.taskID,
		IntentID:       s.intentID,
		IntentTitle:    s.intentTitle,
		Turn:           t.seq,
		Lease:          leaseID,
		LeaseExpiresIn: exp,
		WaitingSecs:    int(b.now().Sub(t.createdAt) / time.Second),
	}
}

// Read serves brain_read for system|tools|history|message. A page and its
// continuation pointer fit the view budget whatever limitChars asks. For the
// lease holder, a read renews the lease and counts as seeing the current turn.
func (b *Broker) Read(p core.Principal, sessionID, part string, index, offset, limitChars int) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.sessions[sessionID]
	if s == nil {
		return "", errUnknownSession
	}
	if err := b.authLocked(p, s); err != nil {
		return "", err
	}
	if s.turn == nil {
		return "", errNoTurn
	}
	limit := b.viewBudget() - readFooter
	if limitChars > 0 && limitChars < limit {
		limit = limitChars
	}
	page, err := delta.ReadPage(s.turn.req, part, index, offset, limit, b.budget())
	if err != nil {
		return "", err
	}
	if l := holderLocked(p, s); l != nil {
		l.seen = s.turn.seq
		b.refreshLeaseLocked(s)
	}
	return page, nil
}

// ToolSchema returns the full JSON schemas of the named tools as ARTEX offered
// them this turn.
func (b *Broker) ToolSchema(p core.Principal, sessionID string, names []string) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.sessions[sessionID]
	if s == nil {
		return "", errUnknownSession
	}
	if err := b.authLocked(p, s); err != nil {
		return "", err
	}
	if s.turn == nil {
		return "", errNoTurn
	}
	if holderLocked(p, s) != nil {
		b.refreshLeaseLocked(s)
	}
	byName := make(map[string]oai.Tool, len(s.turn.tools))
	for _, t := range s.turn.tools {
		byName[t.Function.Name] = t
	}
	var out strings.Builder
	for _, n := range names {
		t, ok := byName[n]
		if !ok {
			fmt.Fprintf(&out, "## %s\n(not offered this turn)\n\n", n)
			continue
		}
		fmt.Fprintf(&out, "## %s\n%s\n", t.Function.Name, strings.TrimSpace(t.Function.Description))
		schema, err := json.MarshalIndent(t.Function.Parameters, "", "  ")
		if err != nil {
			fmt.Fprintf(&out, "(schema unavailable)\n\n")
			continue
		}
		out.WriteString(string(schema))
		out.WriteString("\n\n")
	}
	return out.String(), nil
}

// Reply delivers an agent's answer, then waits for the next turn: Answer, then
// Wait.
func (b *Broker) Reply(ctx context.Context, p core.Principal, sessionID, leaseID string, r Reply, wait time.Duration) (WaitResult, error) {
	res, err := b.Answer(p, sessionID, leaseID, r)
	if err != nil || res.Kind != "delivered" {
		return res, err
	}
	return b.Wait(ctx, p, sessionID, leaseID, wait)
}

// Answer validates an agent's answer to the turn it holds and hands it to the
// model port. Kind is "delivered", or "cancelled" when the turn is gone and
// nothing was sent. A reply given while ARTEX is disconnected is kept for its
// retry within the orphan grace.
func (b *Broker) Answer(p core.Principal, sessionID, leaseID string, r Reply) (WaitResult, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.sessions[sessionID]
	if s == nil {
		return WaitResult{}, errUnknownSession
	}
	if err := b.authLocked(p, s); err != nil {
		return WaitResult{}, err
	}
	if err := b.holdsLeaseLocked(p, s, leaseID); err != nil {
		if res, ok := b.endedLocked(p, s, leaseID); ok {
			return res, nil
		}
		return WaitResult{}, err
	}
	b.refreshLeaseLocked(s)
	t := s.turn
	if t == nil || (t.state != tsClaimed && t.state != tsOrphaned) {
		if t != nil && t.state == tsCancelled {
			b.endLeaseLocked(s, t.reason)
			return WaitResult{Kind: "cancelled", Reason: t.reason}, nil
		}
		return WaitResult{}, errNoTurn
	}
	// The reply answers the turn the agent last saw, or nothing.
	if t.seq != s.lease.seen {
		return WaitResult{}, turnChangedError(t.seq, s.lease.seen)
	}
	// Empty replies are refused (Norma would otherwise re-request the turn).
	if strings.TrimSpace(r.Text) == "" && len(r.ToolCalls) == 0 {
		return WaitResult{}, errors.New("empty reply refused: provide text and/or tool_calls")
	}
	// Validate tool calls against this turn's tools.
	if len(r.ToolCalls) > 0 {
		calls := make([]validate.Call, len(r.ToolCalls))
		for i, c := range r.ToolCalls {
			calls[i] = validate.Call{Name: c.Name, Arguments: c.Arguments}
		}
		if err := b.val.Check(t.tools, calls, r.Force); err != nil {
			return WaitResult{}, err // turn stays open
		}
	}
	// Assign ids and record the answer for echo recognition.
	assigned := make([]ToolCall, len(r.ToolCalls))
	ids := make([]string, len(r.ToolCalls))
	for i, c := range r.ToolCalls {
		id := "call_" + randHex(8)
		assigned[i] = ToolCall{ID: id, Name: c.Name, Arguments: c.Arguments}
		ids[i] = id
	}
	delivered := &Reply{Text: r.Text, Rationale: r.Rationale, ToolCalls: assigned}
	t.reply = delivered
	t.lost = t.state == tsOrphaned // kept for the retry; orphanedAt already runs
	t.state = tsAnswered
	t.answeredAt = b.now()
	s.lastAnswer = &delta.Answer{ToolCallIDs: ids, TextOnly: len(ids) == 0}
	s.lastCalls = assigned
	s.answeredAt = t.answeredAt
	b.sendSignalLocked(t, Signal{Kind: SigReply, Reply: delivered})
	b.bumpSession(s)
	return WaitResult{Kind: "delivered"}, nil
}

// Wait blocks (like Reply's tail) for the next turn / running / ended /
// cancelled, without delivering a reply. While ARTEX waits for the holder's own
// reply it returns that turn's view again (Repeat) instead of waiting.
func (b *Broker) Wait(ctx context.Context, p core.Principal, sessionID, leaseID string, wait time.Duration) (WaitResult, error) {
	b.mu.Lock()
	s := b.sessions[sessionID]
	if s == nil {
		b.mu.Unlock()
		return WaitResult{}, errUnknownSession
	}
	if err := b.authLocked(p, s); err != nil {
		b.mu.Unlock()
		return WaitResult{}, err
	}
	if err := b.holdsLeaseLocked(p, s, leaseID); err != nil {
		res, ok := b.endedLocked(p, s, leaseID)
		b.mu.Unlock()
		if ok {
			return res, nil
		}
		return WaitResult{}, err
	}
	b.refreshLeaseLocked(s)
	b.mu.Unlock()
	return b.awaitNext(ctx, p, s, leaseID, b.capWait(wait))
}

// awaitNext waits for the next turn to appear for s, re-checking access after
// every wait (plan §6.12). The lease cannot expire while it waits, and every
// return renews it; a lease released or replaced meanwhile ends the wait.
func (b *Broker) awaitNext(ctx context.Context, p core.Principal, s *sessionState, leaseID string, wait time.Duration) (WaitResult, error) {
	b.mu.Lock()
	l := s.lease
	if l == nil || l.id != leaseID || l.principal != p.ID {
		b.mu.Unlock()
		return WaitResult{}, errLease
	}
	l.waiters++
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		l.waiters--
		if s.lease == l {
			b.refreshLeaseLocked(s)
		}
		b.mu.Unlock()
	}()

	deadline := b.now().Add(wait)
	for {
		b.mu.Lock()
		if err := b.authLocked(p, s); err != nil {
			b.mu.Unlock()
			return WaitResult{}, err
		}
		if s.lease != l {
			res, ok := b.endedLocked(p, s, leaseID)
			b.mu.Unlock()
			if ok {
				return res, nil
			}
			return WaitResult{}, errLease
		}
		t := s.turn
		// A live turn is the holder's to answer. If it has seen it already
		// (the result that carried it may have been lost), it gets it again;
		// while ARTEX is disconnected, only once the wait is over, because
		// the turn may be about to be cancelled.
		if t != nil && isLive(t.state) &&
			(t.seq > l.seen || t.state != tsOrphaned || !b.now().Before(deadline)) {
			repeat := t.seq <= l.seen
			d := b.deltaLocked(s, t)
			b.refreshLeaseLocked(s) // so the header shows the renewed expiry
			view := delta.DeltaView(b.sessionInfoLocked(s, t), t.req, d, b.budget())
			l.seen = t.seq
			waiting := b.waitingForLocked(p)
			b.mu.Unlock()
			return WaitResult{Kind: "delta", Text: view, Repeat: repeat, Waiting: waiting}, nil
		}
		if t != nil && t.state == tsCancelled {
			reason := t.reason
			b.endLeaseLocked(s, reason)
			b.mu.Unlock()
			return WaitResult{Kind: "cancelled", Reason: reason}, nil
		}
		// A text-only answer ends the conversation, unless ARTEX has not
		// received it yet or a later turn is open.
		textOnly := s.lastAnswer != nil && s.lastAnswer.TextOnly &&
			(t == nil || !isLive(t.state) && !t.lost)
		inflight := append([]ToolCall(nil), s.lastCalls...)
		sinceAns := b.now().Sub(s.answeredAt)
		gen := s.ch
		changed := b.access.Changed()
		waiting := b.waitingForLocked(p)
		b.mu.Unlock()

		now := b.now()
		// A text-only answer with no follow-up turn within the ended-grace
		// window ends the conversation.
		if textOnly && sinceAns >= b.opts.EndedGrace {
			return WaitResult{Kind: "ended"}, nil
		}
		if !now.Before(deadline) {
			if textOnly {
				return WaitResult{Kind: "ended"}, nil
			}
			return WaitResult{Kind: "running", InFlight: inflight, Since: sinceAns, Waiting: waiting}, nil
		}
		d := deadline.Sub(now)
		if textOnly {
			// Wake at the ended-grace boundary so we can report "ended" promptly.
			if g := s.answeredAt.Add(b.opts.EndedGrace).Sub(now); g > 0 && g < d {
				d = g
			}
		}
		if d <= 0 {
			d = time.Millisecond
		}
		timer := time.NewTimer(d)
		select {
		case <-ctx.Done():
			timer.Stop()
			return WaitResult{}, ctx.Err()
		case <-gen:
			timer.Stop()
		case <-changed:
			timer.Stop()
		case <-timer.C:
			timer.Stop()
		}
	}
}

// Release drops the lease. to=queue returns the pending turn to the queue for
// any eligible agent. to=upstream sends the pending turn to the upstream
// (verbatim passthrough before commit, a stream copy after) and pins the
// session: every later turn of it goes straight to the upstream until the
// session is forgotten (Pinned).
func (b *Broker) Release(ctx context.Context, p core.Principal, sessionID, leaseID, to string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.sessions[sessionID]
	if s == nil {
		return errUnknownSession
	}
	if err := b.authLocked(p, s); err != nil {
		return err
	}
	if err := b.holdsLeaseLocked(p, s, leaseID); err != nil {
		if _, ok := b.endedLocked(p, s, leaseID); ok && (to == "queue" || to == "") {
			return nil // the broker ended this lease already: nothing to drop
		}
		return err
	}
	t := s.turn
	switch to {
	case "queue", "":
		s.lease = nil
		if t != nil && t.state == tsClaimed {
			t.state = tsPending
			t.claimedBy = ""
			t.requeuedAt = b.now()
		}
		b.bumpSession(s)
		return nil
	case "upstream":
		s.lease = nil
		if t != nil && isLive(t.state) {
			if t.committed {
				t.state = tsUpstreamed
				b.sendSignalLocked(t, Signal{Kind: SigUpstream})
			} else {
				t.state = tsUpstreamed
			}
		}
		s.pinned = true
		s.pinnedAt = b.now()
		s.lastSeen = s.pinnedAt
		b.bumpSession(s)
		return nil
	default:
		return fmt.Errorf("brain_release: unknown target %q (use queue|upstream)", to)
	}
}

// InFlight returns the tool calls of the last answered turn, so the MCP layer can
// match ARTEX approval items.
func (b *Broker) InFlight(sessionID string) []ToolCall {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.sessions[sessionID]
	if s == nil {
		return nil
	}
	return append([]ToolCall(nil), s.lastCalls...)
}
