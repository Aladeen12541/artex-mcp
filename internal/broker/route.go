package broker

import (
	"context"
	"fmt"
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

// SetRoute applies brain_route: it persists the overrides and updates memory.
// routes maps a role to upstream|agent|agent:<label>|default ("default" removes
// the override). Role "" / on_absent set the task-wide on_absent. Requires the
// operator grant on the task.
func (b *Broker) SetRoute(ctx context.Context, p core.Principal, taskID int64, routes map[core.Role]string, onAbsent string) (map[core.Role]string, error) {
	b.mu.Lock()
	if !b.access.Has(p.ID, taskID, core.GrantOperator) {
		b.mu.Unlock()
		return nil, fmt.Errorf("access denied: you do not hold operator access on task %d", taskID)
	}
	b.mu.Unlock()

	now := b.now()
	// Persist first (outside the lock), then update memory.
	for role, route := range routes {
		if route == core.RouteDefault || route == "" {
			if b.store != nil {
				if err := b.store.DeleteRoute(ctx, taskID, role); err != nil {
					return nil, err
				}
			}
			continue
		}
		if !validRoute(route) {
			return nil, fmt.Errorf("brain_route: invalid route %q for role %q (use upstream|agent|agent:<label>|default)", route, role)
		}
		ov := core.RouteOverride{TaskID: taskID, Role: role, Route: route, SetBy: p.ID, SetAt: now}
		if b.store != nil {
			if err := b.store.SaveRoute(ctx, ov); err != nil {
				return nil, err
			}
		}
	}
	if onAbsent != "" {
		if onAbsent != core.AbsentUpstream && onAbsent != core.AbsentWait && onAbsent != core.AbsentFail {
			return nil, fmt.Errorf("brain_route: invalid on_absent %q (use upstream|wait|fail)", onAbsent)
		}
		ov := core.RouteOverride{TaskID: taskID, Role: core.Role(""), OnAbsent: onAbsent, SetBy: p.ID, SetAt: now}
		if b.store != nil {
			if err := b.store.SaveRoute(ctx, ov); err != nil {
				return nil, err
			}
		}
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	for role, route := range routes {
		if route == core.RouteDefault || route == "" {
			b.deleteRouteMemLocked(taskID, role)
			continue
		}
		b.setRouteMemLocked(core.RouteOverride{TaskID: taskID, Role: role, Route: route, SetBy: p.ID, SetAt: now})
	}
	if onAbsent != "" {
		b.setRouteMemLocked(core.RouteOverride{TaskID: taskID, Role: core.Role(""), OnAbsent: onAbsent, SetBy: p.ID, SetAt: now})
	}
	b.bump() // a route change may let a waiting registration proceed
	return b.effectiveRoutesLocked(taskID), nil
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
	for _, a := range b.attach {
		if now.Sub(a.at) > b.opts.AttachWindow {
			continue
		}
		if a.taskID != 0 && !visible(a.taskID) {
			continue
		}
		if pr, ok := b.access.Principal(a.principal); ok && pr.Label != "" {
			labelSet[pr.Label] = true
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
