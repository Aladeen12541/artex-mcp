package broker

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sort"
	"time"

	"artex-mcp/internal/core"
)

// RouteFor returns the per-task, per-role override set by brain_route, plus the
// effective on_absent (role-specific override, else the task-wide role-"" one).
// ok is true when an override route or on_absent exists.
func (b *Broker) RouteFor(taskID int64, role core.Role) (route, onAbsent string, ok bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	m := b.routes[taskID]
	if m == nil {
		return "", "", false
	}
	if ov, has := m[role]; has {
		if ov.Route != "" {
			route = ov.Route
			ok = true
		}
		if ov.OnAbsent != "" {
			onAbsent = ov.OnAbsent
			ok = true
		}
	}
	if onAbsent == "" {
		if ov, has := m[core.Role("")]; has && ov.OnAbsent != "" {
			onAbsent = ov.OnAbsent
			ok = true
		}
	}
	return route, onAbsent, ok
}

// SetRoute applies brain_route: it persists the overrides, updates memory and
// re-routes the task's turns that still wait for an agent. routes maps a role
// to upstream|agent|agent:<label>|default ("default" removes the override).
// Role "" / on_absent set the task-wide on_absent. Requires the operator grant
// on the task. A refused call changes nothing, now or after a restart.
func (b *Broker) SetRoute(ctx context.Context, p core.Principal, taskID int64, routes map[core.Role]string, onAbsent string) (map[core.Role]string, error) {
	if !b.access.Has(p.ID, taskID, core.GrantOperator) {
		return nil, fmt.Errorf("access denied: you do not hold operator access on task %d", taskID)
	}
	// Check every value before anything is stored.
	for role, route := range routes {
		if route != core.RouteDefault && route != "" && !validRoute(route) {
			return nil, fmt.Errorf("brain_route: invalid route %q for role %q (use upstream|agent|agent:<label>|default)", route, role)
		}
	}
	switch onAbsent {
	case "", core.AbsentUpstream, core.AbsentWait, core.AbsentFail:
	default:
		return nil, fmt.Errorf("brain_route: invalid on_absent %q (use upstream|wait|fail)", onAbsent)
	}

	now := b.now()
	changes := make([]core.RouteOverride, 0, len(routes)+1)
	for role, route := range routes {
		if route == core.RouteDefault {
			route = ""
		}
		changes = append(changes, core.RouteOverride{TaskID: taskID, Role: role, Route: route, SetBy: p.ID, SetAt: now})
	}
	if onAbsent != "" {
		changes = append(changes, core.RouteOverride{TaskID: taskID, Role: core.Role(""), OnAbsent: onAbsent, SetBy: p.ID, SetAt: now})
	}
	if err := b.persistRoutes(ctx, taskID, changes); err != nil {
		return nil, err
	}
	b.grantWaiting(ctx, taskID, routes)

	b.mu.Lock()
	defer b.mu.Unlock()
	for _, ov := range changes {
		if ov.Route == "" && ov.OnAbsent == "" {
			b.deleteRouteMemLocked(taskID, ov.Role)
			continue
		}
		b.setRouteMemLocked(ov)
	}
	for _, s := range b.sessions {
		if s.taskID == taskID {
			b.rerouteLocked(s)
		}
	}
	b.bump() // a route change may let a waiting registration proceed
	return b.effectiveRoutesLocked(taskID), nil
}

// persistRoutes stores the changes, or none of them: when one cannot be
// stored, those already stored are put back as they were.
func (b *Broker) persistRoutes(ctx context.Context, taskID int64, changes []core.RouteOverride) error {
	if b.store == nil {
		return nil
	}
	b.mu.Lock()
	before := maps.Clone(b.routes[taskID])
	b.mu.Unlock()
	store := func(ctx context.Context, ov core.RouteOverride) error {
		if ov.Route == "" && ov.OnAbsent == "" {
			return b.store.DeleteRoute(ctx, taskID, ov.Role)
		}
		return b.store.SaveRoute(ctx, ov)
	}
	for i, ov := range changes {
		err := store(ctx, ov)
		if err == nil {
			continue
		}
		undo := context.WithoutCancel(ctx) // the caller may be gone by now
		for _, done := range changes[:i+1] {
			prev := before[done.Role] // the zero value deletes the row
			prev.TaskID, prev.Role = taskID, done.Role
			if uerr := store(undo, prev); uerr != nil {
				b.opts.Logger.Warn("broker: a refused route change could not be undone", "task", taskID, "role", done.Role, "err", uerr)
			}
		}
		return err
	}
	return nil
}

// grantWaiting gives an agent named by a new route access to the task when one
// of the task's turns waits for that role: what the model port does for a turn
// that arrives on an agent:<label> route.
func (b *Broker) grantWaiting(ctx context.Context, taskID int64, routes map[core.Role]string) {
	b.mu.Lock()
	var labels []string
	for _, s := range b.sessions {
		if s.taskID == taskID && s.turn != nil && s.turn.state == tsPending {
			if l := labelOf(routes[s.role]); l != "" && !slices.Contains(labels, l) {
				labels = append(labels, l)
			}
		}
	}
	b.mu.Unlock()
	for _, l := range labels {
		pr, ok := b.access.PrincipalByLabel(l)
		if !ok {
			continue
		}
		if err := b.access.GrantAuto(ctx, pr.ID, taskID, []core.Grant{core.GrantSession, core.GrantReview}, core.GrantSourceAddressed); err != nil {
			b.opts.Logger.Warn("GrantAuto failed", "err", err)
		}
	}
}

// rerouteLocked applies the task's current overrides to a turn of the session
// that no agent has claimed: a route to the upstream sends it there, another
// agent route offers it to that agent, and on_absent applies as it is now. A
// claimed turn stays with its holder; the next one follows the new route.
func (b *Broker) rerouteLocked(s *sessionState) {
	t := s.turn
	if t == nil || !isLive(t.state) || s.pinned {
		return
	}
	route, onAbsent := t.defaultRoute, t.defaultOnAbsent
	m := b.routes[s.taskID]
	if ov := m[s.role]; ov.Route != "" {
		route = ov.Route
	}
	if oa := m[s.role].OnAbsent; oa != "" {
		onAbsent = oa
	} else if oa := m[core.Role("")].OnAbsent; oa != "" {
		onAbsent = oa
	}
	if onAbsent != "" {
		t.onAbsent = onAbsent
	}
	if t.state != tsPending || route == "" {
		return
	}
	if route == core.RouteUpstream {
		t.state = tsUpstreamed
		if t.committed {
			b.sendSignalLocked(t, Signal{Kind: SigUpstream})
		}
	} else {
		s.route = route
	}
	b.bumpSession(s)
}

func validRoute(route string) bool {
	switch {
	case route == core.RouteUpstream, route == core.RouteAgent:
		return true
	case len(route) > len(core.RouteAgentPrefix) && route[:len(core.RouteAgentPrefix)] == core.RouteAgentPrefix:
		return true
	default:
		return false
	}
}

func (b *Broker) setRouteMemLocked(ov core.RouteOverride) {
	m := b.routes[ov.TaskID]
	if m == nil {
		m = make(map[core.Role]core.RouteOverride)
		b.routes[ov.TaskID] = m
	}
	// Merge: a role-"" on_absent-only override and a role override coexist.
	cur := m[ov.Role]
	if ov.Route != "" {
		cur.Route = ov.Route
	}
	if ov.OnAbsent != "" {
		cur.OnAbsent = ov.OnAbsent
	}
	cur.TaskID = ov.TaskID
	cur.Role = ov.Role
	cur.SetBy = ov.SetBy
	cur.SetAt = ov.SetAt
	m[ov.Role] = cur
}

func (b *Broker) deleteRouteMemLocked(taskID int64, role core.Role) {
	if m := b.routes[taskID]; m != nil {
		delete(m, role)
		if len(m) == 0 {
			delete(b.routes, taskID)
		}
	}
}

func (b *Broker) effectiveRoutesLocked(taskID int64) map[core.Role]string {
	out := make(map[core.Role]string)
	for role, ov := range b.routes[taskID] {
		if ov.Route != "" {
			out[role] = ov.Route
		} else if ov.OnAbsent != "" && role == core.Role("") {
			out[role] = "on_absent=" + ov.OnAbsent
		}
	}
	return out
}

// NoteCreating marks that a principal is creating a task; it keeps registrations
// for the about-to-exist task waiting instead of applying on_absent.
func (b *Broker) NoteCreating(principalID string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.creating[principalID]++
	b.bump()
}

// DoneCreating clears a NoteCreating. taskID is accepted for symmetry/auditing.
func (b *Broker) DoneCreating(principalID string, taskID int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.creating[principalID] > 0 {
		b.creating[principalID]--
		if b.creating[principalID] == 0 {
			delete(b.creating, principalID)
		}
	}
	b.bump()
}

// Pinned reports whether brain_release(to=upstream) pinned the session to the
// upstream; the model port then sends the turn straight there. A pinned
// session is touched on every call, so it is forgotten (and the pin with it)
// only after 10 × the lease TTL with no turn, or on restart.
func (b *Broker) Pinned(sessionID string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.sessions[sessionID]
	if s == nil || !s.pinned {
		return false
	}
	s.lastSeen = b.now()
	return true
}

// --- Status ----------------------------------------------------------------

// Snapshot is the broker view for brain_status, filtered to the principal's
// visible tasks.
type Snapshot struct {
	Pending        []PendingTurn
	Routes         []core.RouteOverride
	Leases         int
	AttachedLabels []string
	Pinned         []PinnedSession
}

// PinnedSession is a session brain_release(to=upstream) handed to the upstream.
type PinnedSession struct {
	Session string
	TaskID  int64
	Role    core.Role
	Since   time.Time
}

// PendingTurn is one pending/claimed turn visible to the principal.
type PendingTurn struct {
	Session     string
	TaskID      int64
	Role        core.Role
	State       string
	WaitingSecs int
}

// Status returns a snapshot filtered to tasks on which the principal holds
// session or review access.
func (b *Broker) Status(p core.Principal) Snapshot {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	visible := func(taskID int64) bool {
		return b.access.Has(p.ID, taskID, core.GrantSession) || b.access.Has(p.ID, taskID, core.GrantReview)
	}
	var snap Snapshot
	leases := 0
	labelSet := map[string]bool{}
	for _, s := range b.sessions {
		if !visible(s.taskID) {
			continue
		}
		if s.lease.live(now) {
			leases++
		}
		if s.pinned {
			snap.Pinned = append(snap.Pinned, PinnedSession{Session: s.id, TaskID: s.taskID, Role: s.role, Since: s.pinnedAt})
		}
		if s.turn != nil && isLive(s.turn.state) {
			snap.Pending = append(snap.Pending, PendingTurn{
				Session:     s.id,
				TaskID:      s.taskID,
				Role:        s.role,
				State:       stateName(s.turn.state),
				WaitingSecs: int(now.Sub(s.turn.createdAt) / time.Second),
			})
		}
	}
	snap.Leases = leases
	for pid := range b.attach {
		pr, ok := b.access.Principal(pid)
		if !ok || pr.Label == "" {
			continue
		}
		for _, a := range b.presentLocked(pid, now) {
			if a.taskID == 0 || visible(a.taskID) {
				labelSet[pr.Label] = true
			}
		}
	}
	for l := range labelSet {
		snap.AttachedLabels = append(snap.AttachedLabels, l)
	}
	sort.Strings(snap.AttachedLabels)
	for taskID, m := range b.routes {
		if !visible(taskID) {
			continue
		}
		for _, ov := range m {
			snap.Routes = append(snap.Routes, ov)
		}
	}
	sort.Slice(snap.Pending, func(i, j int) bool {
		return snap.Pending[i].WaitingSecs > snap.Pending[j].WaitingSecs
	})
	sort.Slice(snap.Pinned, func(i, j int) bool { return snap.Pinned[i].Session < snap.Pinned[j].Session })
	return snap
}

func stateName(s turnState) string {
	switch s {
	case tsPending:
		return "pending"
	case tsClaimed:
		return "claimed"
	case tsAnswered:
		return "answered"
	case tsOrphaned:
		return "orphaned"
	case tsCancelled:
		return "cancelled"
	case tsUpstreamed:
		return "upstreamed"
	default:
		return "unknown"
	}
}
