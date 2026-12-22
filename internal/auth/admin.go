package auth

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"slices"
	"sort"
	"time"

	"artex-mcp/internal/core"
)

// Admin edits the tokens file for the `artex-mcp token` commands. Every
// change takes an exclusive lock on <file>.lock, re-reads and validates the
// file, and replaces it atomically (temporary file + rename, mode 0600), so
// the tokens file's directory must be writable. A running server picks the
// change up within its poll interval, or at once on SIGHUP.
type Admin struct {
	path  string
	store GrantStore // nil: automatic grants are neither listed nor removed
	now   func() time.Time
	rand  io.Reader
}

// NewAdmin returns an Admin for the tokens file at path. store may be nil
// when the turnlog database is not reachable.
func NewAdmin(path string, store GrantStore) *Admin {
	return &Admin{path: path, store: store, now: time.Now, rand: rand.Reader}
}

// PrincipalInfo describes one principal for `token list`. It never includes
// the token or its digest.
type PrincipalInfo struct {
	ID          string
	Label       string
	CreateTasks bool
	CreatedAt   time.Time
	Grants      []TaskGrants // explicit grants from the tokens file
	AutoGrants  []AutoGrant  // persisted automatic grants (nil without a store)
}

// TaskGrants is one explicit grant entry.
type TaskGrants struct {
	Task   string // a task id, or "*" for every task
	Grants []core.Grant
}

// TokenPrefix starts every generated token.
const TokenPrefix = "amcp_"

// AddToken creates a principal with a fresh 256-bit token and no grants.
// The token is returned once and only its SHA-256 is stored.
func (a *Admin) AddToken(label string) (token string, err error) {
	if !labelRE.MatchString(label) {
		return "", fmt.Errorf("auth: label must be 1-63 characters of a-z, 0-9, '.', '_' or '-', starting with a letter or digit")
	}
	err = a.edit(func(doc *tokenFile) error {
		for _, p := range doc.Principals {
			if p.Label == label {
				return fmt.Errorf("auth: label %q already exists", label)
			}
		}
		secret := make([]byte, 32)
		if _, err := io.ReadFull(a.rand, secret); err != nil {
			return fmt.Errorf("auth: generate token: %w", err)
		}
		token = TokenPrefix + hex.EncodeToString(secret)
		id, err := a.newID(doc)
		if err != nil {
			return err
		}
		h := tokenHash(token)
		doc.Principals = append(doc.Principals, filePrincipal{
			ID:          id,
			Label:       label,
			TokenSHA256: hex.EncodeToString(h[:]),
			CreatedAt:   a.now().UTC().Truncate(time.Second),
		})
		return nil
	})
	if err != nil {
		return "", err
	}
	return token, nil
}

func (a *Admin) newID(doc *tokenFile) (string, error) {
	for range 8 {
		b := make([]byte, 12)
		if _, err := io.ReadFull(a.rand, b); err != nil {
			return "", fmt.Errorf("auth: generate id: %w", err)
		}
		id := "p_" + hex.EncodeToString(b)
		if !slices.ContainsFunc(doc.Principals, func(p filePrincipal) bool { return p.ID == id }) {
			return id, nil
		}
	}
	return "", fmt.Errorf("auth: could not generate a unique id")
}

// List returns every principal sorted by label.
func (a *Admin) List(ctx context.Context) ([]PrincipalInfo, error) {
	doc, err := readOrEmpty(a.path)
	if err != nil {
		return nil, fmt.Errorf("auth: %w", err)
	}
	if _, err := compile(doc); err != nil {
		return nil, fmt.Errorf("auth: tokens file %s: %w", a.path, err)
	}
	var auto []AutoGrant
	if a.store != nil {
		if auto, err = a.store.LoadAutoGrants(ctx); err != nil {
			return nil, fmt.Errorf("auth: load automatic grants: %w", err)
		}
	}
	out := make([]PrincipalInfo, 0, len(doc.Principals))
	for _, p := range doc.Principals {
		info := PrincipalInfo{ID: p.ID, Label: p.Label, CreateTasks: p.CreateTasks, CreatedAt: p.CreatedAt}
		for _, g := range p.Grants {
			set, _ := parseGrants(g.Grants)
			info.Grants = append(info.Grants, TaskGrants{Task: g.Task.String(), Grants: set.list()})
		}
		for _, ag := range auto {
			if ag.PrincipalID == p.ID {
				info.AutoGrants = append(info.AutoGrants, ag)
			}
		}
		out = append(out, info)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Label < out[j].Label })
	return out, nil
}

// Revoke removes the principal (its token stops working at the server's
// next reload) and then its automatic grants.
func (a *Admin) Revoke(ctx context.Context, label string) error {
	var id string
	err := a.edit(func(doc *tokenFile) error {
		i := slices.IndexFunc(doc.Principals, func(p filePrincipal) bool { return p.Label == label })
		if i < 0 {
			return fmt.Errorf("auth: no principal labelled %q", label)
		}
		id = doc.Principals[i].ID
		doc.Principals = slices.Delete(doc.Principals, i, i+1)
		return nil
	})
	if err != nil {
		return err
	}
	if a.store != nil {
		if err := a.store.DeleteAutoGrants(ctx, id, 0, nil); err != nil {
			return fmt.Errorf("auth: principal revoked, but its automatic grants were not removed: %w", err)
		}
	}
	return nil
}

// Grant adds explicit grants on a task id or "*" (every task).
func (a *Admin) Grant(label, task string, grants ...core.Grant) error {
	ref, err := parseTaskRef(task)
	if err != nil {
		return fmt.Errorf("auth: %w", err)
	}
	set, err := parseGrants(grants)
	if err != nil {
		return fmt.Errorf("auth: %w", err)
	}
	if set == 0 {
		return fmt.Errorf("auth: name at least one grant")
	}
	return a.edit(func(doc *tokenFile) error {
		p, err := findLabel(doc, label)
		if err != nil {
			return err
		}
		for i, g := range p.Grants {
			if g.Task == ref {
				have, _ := parseGrants(g.Grants)
				p.Grants[i].Grants = (have | set).list()
				return nil
			}
		}
		p.Grants = append(p.Grants, fileGrant{Task: ref, Grants: set.list()})
		return nil
	})
}

// Ungrant withdraws grants (all of them when none are named) on a task id,
// or on every task with "*". It removes both explicit grants and persisted
// automatic grants. A "*" grant keeps covering a task until "*" itself is
// ungranted. The tokens file is rewritten even when only automatic grants
// changed, so a running server reloads both.
func (a *Admin) Ungrant(ctx context.Context, label, task string, grants ...core.Grant) error {
	ref, err := parseTaskRef(task)
	if err != nil {
		return fmt.Errorf("auth: %w", err)
	}
	set, err := parseGrants(grants)
	if err != nil {
		return fmt.Errorf("auth: %w", err)
	}
	if len(grants) == 0 {
		set = everyGrant
	}
	var id string
	return a.edit(func(doc *tokenFile) error {
		p, err := findLabel(doc, label)
		if err != nil {
			return err
		}
		id = p.ID
		kept := p.Grants[:0]
		for _, g := range p.Grants {
			if ref.all || g.Task == ref {
				have, _ := parseGrants(g.Grants)
				if have &^= set; have == 0 {
					continue
				}
				g.Grants = have.list()
			}
			kept = append(kept, g)
		}
		p.Grants = kept
		if a.store == nil {
			return nil
		}
		// Inside the lock and before the rewrite, so the reload the rewrite
		// triggers already sees the automatic grants gone.
		var taskID int64
		if !ref.all {
			taskID = ref.id
		}
		if err := a.store.DeleteAutoGrants(ctx, id, taskID, set.list()); err != nil {
			return fmt.Errorf("auth: remove automatic grants: %w", err)
		}
		return nil
	})
}

// SetCreateTasks sets the principal's permission to call artex_task_create.
func (a *Admin) SetCreateTasks(label string, allow bool) error {
	return a.edit(func(doc *tokenFile) error {
		p, err := findLabel(doc, label)
		if err != nil {
			return err
		}
		p.CreateTasks = allow
		return nil
	})
}

// edit runs change on the current document under the lock, validates the
// result and writes it atomically.
func (a *Admin) edit(change func(doc *tokenFile) error) error {
	unlock, err := lockTokenFile(a.path)
	if err != nil {
		return fmt.Errorf("auth: %w", err)
	}
	defer unlock()
	doc, err := readOrEmpty(a.path)
	if err != nil {
		return fmt.Errorf("auth: %w", err)
	}
	if _, err := compile(doc); err != nil {
		return fmt.Errorf("auth: tokens file %s is invalid, fix it first: %w", a.path, err)
	}
	if err := change(doc); err != nil {
		return err
	}
	if _, err := compile(doc); err != nil {
		return fmt.Errorf("auth: %w", err)
	}
	if err := writeTokenFile(a.path, doc); err != nil {
		return fmt.Errorf("auth: write tokens file: %w", err)
	}
	return nil
}

func findLabel(doc *tokenFile, label string) (*filePrincipal, error) {
	for i := range doc.Principals {
		if doc.Principals[i].Label == label {
			return &doc.Principals[i], nil
		}
	}
	return nil, fmt.Errorf("auth: no principal labelled %q", label)
}
