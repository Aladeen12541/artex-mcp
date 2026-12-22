// Package auth implements core.Access: MCP principals and their per-task
// grants (implementation plan §6.12).
//
// Principals and their explicit grants live in the tokens file (YAML, mode
// 0600), which holds only SHA-256 digests of the bearer tokens. Automatic
// grants (a turn addressed to an agent, a task created by an agent) are
// persisted through a GrantStore, implemented by internal/turnlog. A Policy
// reloads the file atomically when it changes; an invalid file denies
// everything until it is fixed. Admin edits the file for the CLI.
package auth

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/signal"
	"slices"
	"sort"
	"sync"
	"syscall"
	"time"
	"unicode"

	"artex-mcp/internal/core"
)

// Errors returned by GrantAuto and Admin.
var (
	ErrPolicyInvalid    = errors.New("auth: tokens file is invalid; all access is denied")
	ErrUnknownPrincipal = errors.New("auth: unknown principal")
)

// Options tunes a Policy. The zero value is usable.
type Options struct {
	Logger       *slog.Logger     // default slog.Default()
	PollInterval time.Duration    // how often Run checks the file; default 2s
	Now          func() time.Time // clock for grant timestamps; default time.Now
}

// Policy is the live access policy. It implements core.Access and is safe
// for concurrent use.
type Policy struct {
	path  string
	store GrantStore
	log   *slog.Logger
	poll  time.Duration
	now   func() time.Time

	writeMu sync.Mutex // serialises reloads and GrantAuto (store write + memory update)

	mu      sync.RWMutex
	valid   bool
	pol     *compiled
	auto    map[string]map[int64]grantSet // principal ID → task → automatic grants
	stamp   os.FileInfo                   // the file as last read; nil if it could not be opened
	loadErr error
	changed chan struct{}
}

var _ core.Access = (*Policy)(nil)

// Open loads the tokens file and the persisted automatic grants. Unlike a
// later reload, a failure here is returned as an error.
func Open(ctx context.Context, path string, store GrantStore, opts Options) (*Policy, error) {
	if store == nil {
		return nil, errors.New("auth: a grant store is required")
	}
	p := &Policy{
		path:    path,
		store:   store,
		log:     opts.Logger,
		poll:    opts.PollInterval,
		now:     opts.Now,
		changed: make(chan struct{}),
	}
	if p.log == nil {
		p.log = slog.Default()
	}
	if p.poll <= 0 {
		p.poll = 2 * time.Second
	}
	if p.now == nil {
		p.now = time.Now
	}
	if err := p.Reload(ctx); err != nil {
		return nil, err
	}
	return p, nil
}

// Reload re-reads the tokens file and the automatic grants and swaps them in
// at once. On failure every check denies until a later reload succeeds.
// Changed fires either way.
func (p *Policy) Reload(ctx context.Context) error {
	p.writeMu.Lock()
	defer p.writeMu.Unlock()

	doc, fi, err := readTokenFile(p.path)
	var pol *compiled
	if err == nil {
		pol, err = compile(doc)
		if err != nil {
			err = fmt.Errorf("tokens file %s: %w", p.path, err)
		}
	}
	var auto map[string]map[int64]grantSet
	if err == nil {
		auto, err = p.loadAuto(ctx)
	}

	p.mu.Lock()
	p.stamp = fi
	if err != nil {
		p.valid, p.pol, p.auto, p.loadErr = false, nil, nil, err
	} else {
		p.valid, p.pol, p.auto, p.loadErr = true, pol, auto, nil
	}
	p.signalLocked()
	p.mu.Unlock()

	if err != nil {
		p.log.Error("access policy invalid; denying all MCP access", "err", err)
		return fmt.Errorf("auth: %w", err)
	}
	p.log.Info("access policy loaded", "principals", len(pol.byID))
	return nil
}

func (p *Policy) loadAuto(ctx context.Context) (map[string]map[int64]grantSet, error) {
	rows, err := p.store.LoadAutoGrants(ctx)
	if err != nil {
		return nil, fmt.Errorf("load automatic grants: %w", err)
	}
	auto := map[string]map[int64]grantSet{}
	for _, r := range rows {
		bit, ok := grantBits[r.Grant]
		if !ok || r.TaskID <= 0 {
			continue // written by a newer version; ignore rather than invalidate everything
		}
		if auto[r.PrincipalID] == nil {
			auto[r.PrincipalID] = map[int64]grantSet{}
		}
		auto[r.PrincipalID][r.TaskID] |= bit
	}
	return auto, nil
}

// Run reloads the policy when the file changes (checked every PollInterval)
// and on SIGHUP, until ctx is done.
func (p *Policy) Run(ctx context.Context) {
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	defer signal.Stop(hup)
	t := time.NewTicker(p.poll)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-hup:
			_ = p.Reload(ctx)
		case <-t.C:
			if p.fileChanged() {
				_ = p.Reload(ctx)
			}
		}
	}
}

func (p *Policy) fileChanged() bool {
	fi, err := os.Stat(p.path)
	p.mu.RLock()
	old := p.stamp
	p.mu.RUnlock()
	if err != nil {
		// Gone or unreadable: reload (and deny) unless that is already the state.
		return old != nil || !errors.Is(err, fs.ErrNotExist)
	}
	return old == nil || !os.SameFile(old, fi) || !old.ModTime().Equal(fi.ModTime()) ||
		old.Size() != fi.Size() || old.Mode() != fi.Mode()
}

// signalLocked wakes everyone waiting on Changed. p.mu must be held.
func (p *Policy) signalLocked() {
	close(p.changed)
	p.changed = make(chan struct{})
}

// Changed returns a channel that is closed at the next policy change:
// a reload (valid or not), a revocation or any new grant.
func (p *Policy) Changed() <-chan struct{} {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.changed
}

// Valid reports whether the current policy loaded cleanly.
func (p *Policy) Valid() bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.valid
}

// Err returns the reason the policy is invalid, or nil.
func (p *Policy) Err() error {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.loadErr
}

// maxTokenLen bounds what Authenticate hashes.
const maxTokenLen = 512

// Authenticate maps a bearer token to its principal.
func (p *Policy) Authenticate(token string) (core.Principal, bool) {
	if len(token) < 16 || len(token) > maxTokenLen || hasSpaceOrControl(token) {
		return core.Principal{}, false
	}
	h := tokenHash(token)
	p.mu.RLock()
	defer p.mu.RUnlock()
	if !p.valid {
		return core.Principal{}, false
	}
	if pr := p.pol.byHash[h]; pr != nil {
		return pr.Principal, true
	}
	return core.Principal{}, false
}

// Principal looks a principal up by ID.
func (p *Policy) Principal(id string) (core.Principal, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if !p.valid {
		return core.Principal{}, false
	}
	if pr := p.pol.byID[id]; pr != nil {
		return pr.Principal, true
	}
	return core.Principal{}, false
}

// PrincipalByLabel looks a principal up by label.
func (p *Policy) PrincipalByLabel(label string) (core.Principal, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if !p.valid {
		return core.Principal{}, false
	}
	if pr := p.pol.byLabel[label]; pr != nil {
		return pr.Principal, true
	}
	return core.Principal{}, false
}

// Principals lists every principal, sorted by label (empty when invalid).
func (p *Policy) Principals() []core.Principal {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if !p.valid {
		return nil
	}
	out := make([]core.Principal, 0, len(p.pol.byID))
	for _, pr := range p.pol.byID {
		out = append(out, pr.Principal)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Label < out[j].Label })
	return out
}

// Has reports whether the principal holds g on the task, explicitly
// (task id or "*") or automatically.
func (p *Policy) Has(principalID string, taskID int64, g core.Grant) bool {
	bit, ok := grantBits[g]
	if !ok || taskID <= 0 {
		return false
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	if !p.valid {
		return false
	}
	pr := p.pol.byID[principalID]
	if pr == nil {
		return false
	}
	return (pr.wildcard|pr.static[taskID]|p.auto[principalID][taskID])&bit != 0
}

// Tasks lists the tasks on which the principal holds g, ascending.
// all=true means a "*" grant covers every task.
func (p *Policy) Tasks(principalID string, g core.Grant) (all bool, taskIDs []int64) {
	bit, ok := grantBits[g]
	if !ok {
		return false, nil
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	if !p.valid {
		return false, nil
	}
	pr := p.pol.byID[principalID]
	if pr == nil {
		return false, nil
	}
	if pr.wildcard&bit != 0 {
		return true, nil
	}
	for id, set := range pr.static {
		if set&bit != 0 {
			taskIDs = append(taskIDs, id)
		}
	}
	for id, set := range p.auto[principalID] {
		if set&bit != 0 && pr.static[id]&bit == 0 {
			taskIDs = append(taskIDs, id)
		}
	}
	slices.Sort(taskIDs)
	return false, taskIDs
}

// GrantAuto persists automatic grants, then applies them. It is idempotent:
// grants the principal already holds automatically are not written again.
// A source confers only what plan §6.12 allows: addressed → session, review;
// creator → review, operator, session. Transcript is never automatic.
func (p *Policy) GrantAuto(ctx context.Context, principalID string, taskID int64, grants []core.Grant, source string) error {
	allowed, ok := autoAllowed[source]
	if !ok {
		return fmt.Errorf("auth: %q is not an automatic grant source", source)
	}
	if taskID <= 0 {
		return fmt.Errorf("auth: invalid task id %d", taskID)
	}
	set, err := parseGrants(grants)
	if err != nil {
		return fmt.Errorf("auth: %w", err)
	}
	if extra := set &^ allowed; extra != 0 {
		return fmt.Errorf("auth: source %s cannot confer %v", source, extra.list())
	}

	p.writeMu.Lock()
	defer p.writeMu.Unlock()

	p.mu.RLock()
	valid := p.valid
	var known bool
	var have grantSet
	if valid {
		known = p.pol.byID[principalID] != nil
		have = p.auto[principalID][taskID]
	}
	p.mu.RUnlock()
	switch {
	case !valid:
		return ErrPolicyInvalid
	case !known:
		return ErrUnknownPrincipal
	}
	missing := set &^ have
	if missing == 0 {
		return nil
	}
	now := p.now().UTC()
	rows := make([]AutoGrant, 0, len(allGrants))
	for _, g := range missing.list() {
		rows = append(rows, AutoGrant{PrincipalID: principalID, TaskID: taskID, Grant: g, Source: source, GrantedAt: now})
	}
	if err := p.store.SaveAutoGrants(ctx, rows); err != nil {
		return fmt.Errorf("auth: persist automatic grant: %w", err)
	}

	p.mu.Lock()
	if p.auto[principalID] == nil {
		p.auto[principalID] = map[int64]grantSet{}
	}
	p.auto[principalID][taskID] |= missing
	p.signalLocked()
	p.mu.Unlock()
	p.log.Info("automatic grant", "principal", principalID, "task", taskID, "grants", missing.list(), "source", source)
	return nil
}

func hasSpaceOrControl(s string) bool {
	for _, r := range s {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return true
		}
	}
	return false
}
