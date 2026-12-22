// Package fakes provides in-memory implementations of the core interfaces for
// tests: an Access policy, a TaskResolver, a RouteStore and a Recorder. They
// hold only synthetic data and never touch the network or disk.
package fakes

import (
	"context"
	"maps"
	"sync"

	"artex-mcp/internal/core"
)

// Access is an in-memory core.Access. All methods are safe for concurrent use.
type Access struct {
	mu      sync.Mutex
	byID    map[string]core.Principal
	byLabel map[string]core.Principal
	byToken map[string]string // token → principal id
	grants  map[string]map[int64]map[core.Grant]bool
	changed chan struct{}
}

// NewAccess returns an empty Access.
func NewAccess() *Access {
	return &Access{
		byID:    map[string]core.Principal{},
		byLabel: map[string]core.Principal{},
		byToken: map[string]string{},
		grants:  map[string]map[int64]map[core.Grant]bool{},
		changed: make(chan struct{}),
	}
}

// AddPrincipal registers a principal (and optional token).
func (a *Access) AddPrincipal(p core.Principal, token string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.byID[p.ID] = p
	if p.Label != "" {
		a.byLabel[p.Label] = p
	}
	if token != "" {
		a.byToken[token] = p.ID
	}
	a.fireLocked()
}

// Grant adds grants for a principal on a task.
func (a *Access) Grant(pid string, task int64, gs ...core.Grant) {
	a.mu.Lock()
	defer a.mu.Unlock()
	m := a.grants[pid]
	if m == nil {
		m = map[int64]map[core.Grant]bool{}
		a.grants[pid] = m
	}
	t := m[task]
	if t == nil {
		t = map[core.Grant]bool{}
		m[task] = t
	}
	for _, g := range gs {
		t[g] = true
	}
	a.fireLocked()
}

// Revoke removes a grant and fires Changed.
func (a *Access) Revoke(pid string, task int64, g core.Grant) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if m := a.grants[pid]; m != nil {
		if t := m[task]; t != nil {
			delete(t, g)
		}
	}
	a.fireLocked()
}

// RemovePrincipal forgets a principal and its grants, as revoking its token
// does.
func (a *Access) RemovePrincipal(pid string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.byLabel, a.byID[pid].Label)
	delete(a.byID, pid)
	delete(a.grants, pid)
	maps.DeleteFunc(a.byToken, func(_, id string) bool { return id == pid })
	a.fireLocked()
}

func (a *Access) fireLocked() {
	close(a.changed)
	a.changed = make(chan struct{})
}

func (a *Access) Authenticate(token string) (core.Principal, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	id, ok := a.byToken[token]
	if !ok {
		return core.Principal{}, false
	}
	p, ok := a.byID[id]
	return p, ok
}

func (a *Access) Principal(id string) (core.Principal, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	p, ok := a.byID[id]
	return p, ok
}

func (a *Access) PrincipalByLabel(label string) (core.Principal, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	p, ok := a.byLabel[label]
	return p, ok
}

func (a *Access) Has(pid string, task int64, g core.Grant) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if m := a.grants[pid]; m != nil {
		if t := m[task]; t != nil {
			return t[g]
		}
	}
	return false
}

func (a *Access) Tasks(pid string, g core.Grant) (bool, []int64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []int64
	if m := a.grants[pid]; m != nil {
		for task, t := range m {
			if t[g] {
				out = append(out, task)
			}
		}
	}
	return false, out
}

func (a *Access) GrantAuto(ctx context.Context, pid string, task int64, gs []core.Grant, source string) error {
	a.Grant(pid, task, gs...)
	return nil
}

func (a *Access) Changed() <-chan struct{} {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.changed
}

// Resolver maps exploration ids to task ids. By default it is the identity map;
// explicit entries override it, and Missing hides an id.
type Resolver struct {
	mu      sync.Mutex
	entries map[int64]int64
	missing map[int64]bool
}

// NewResolver returns an identity resolver.
func NewResolver() *Resolver {
	return &Resolver{entries: map[int64]int64{}, missing: map[int64]bool{}}
}

// Map makes exploration e resolve to task t.
func (r *Resolver) Map(e, t int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.entries[e] = t
}

// Missing makes exploration e unresolvable.
func (r *Resolver) Missing(e int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.missing[e] = true
}

func (r *Resolver) TaskForExploration(ctx context.Context, e int64) (int64, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.missing[e] {
		return 0, false, nil
	}
	if t, ok := r.entries[e]; ok {
		return t, true, nil
	}
	return e, true, nil // identity
}

// RouteStore is an in-memory core.RouteStore.
type RouteStore struct {
	mu     sync.Mutex
	routes map[int64]map[core.Role]core.RouteOverride
}

// NewRouteStore returns an empty store.
func NewRouteStore() *RouteStore {
	return &RouteStore{routes: map[int64]map[core.Role]core.RouteOverride{}}
}

func (s *RouteStore) LoadRoutes(ctx context.Context) ([]core.RouteOverride, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []core.RouteOverride
	for _, m := range s.routes {
		for _, ov := range m {
			out = append(out, ov)
		}
	}
	return out, nil
}

func (s *RouteStore) SaveRoute(ctx context.Context, r core.RouteOverride) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.routes[r.TaskID]
	if m == nil {
		m = map[core.Role]core.RouteOverride{}
		s.routes[r.TaskID] = m
	}
	m[r.Role] = r
	return nil
}

func (s *RouteStore) DeleteRoute(ctx context.Context, taskID int64, role core.Role) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if m := s.routes[taskID]; m != nil {
		delete(m, role)
	}
	return nil
}

func (s *RouteStore) DeleteTaskRoutes(ctx context.Context, taskID int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.routes, taskID)
	return nil
}

// Count returns how many overrides are stored.
func (s *RouteStore) Count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, m := range s.routes {
		n += len(m)
	}
	return n
}

// Recorder records turns and actions in memory.
type Recorder struct {
	mu      sync.Mutex
	Turns   []core.TurnRecord
	Actions []core.ActionRecord
}

// NewRecorder returns an empty Recorder.
func NewRecorder() *Recorder { return &Recorder{} }

func (r *Recorder) RecordTurn(ctx context.Context, rec core.TurnRecord) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.Turns = append(r.Turns, rec)
	return nil
}

func (r *Recorder) RecordAction(ctx context.Context, a core.ActionRecord) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.Actions = append(r.Actions, a)
	return nil
}

// Lock and Unlock guard Turns and Actions for a test that reads them.
func (r *Recorder) Lock()   { r.mu.Lock() }
func (r *Recorder) Unlock() { r.mu.Unlock() }

// Outcomes returns the outcome codes of recorded turns, in order.
func (r *Recorder) Outcomes() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, len(r.Turns))
	for i, t := range r.Turns {
		out[i] = t.Outcome
	}
	return out
}
