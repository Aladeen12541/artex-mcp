package auth

import (
	"context"
	"fmt"
	"time"

	"artex-mcp/internal/core"
)

// AutoGrant is one persisted automatic grant (plan §6.12, "How an agent gets
// access to a task").
type AutoGrant struct {
	PrincipalID string
	TaskID      int64
	Grant       core.Grant
	Source      string // core.GrantSourceAddressed | core.GrantSourceCreator
	GrantedAt   time.Time
}

// GrantStore persists automatic grants. internal/turnlog implements it in the
// turnlog database (table grants).
type GrantStore interface {
	// LoadAutoGrants returns every persisted automatic grant.
	LoadAutoGrants(ctx context.Context) ([]AutoGrant, error)
	// SaveAutoGrants stores grants in one transaction. A (principal, task,
	// grant) row that already exists keeps its original source and time.
	SaveAutoGrants(ctx context.Context, gs []AutoGrant) error
	// DeleteAutoGrants removes a principal's automatic grants on one task
	// (taskID > 0) or on every task (taskID == 0); only the listed grants, or
	// all of them when grants is empty.
	DeleteAutoGrants(ctx context.Context, principalID string, taskID int64, grants []core.Grant) error
}

// grantSet is a bit set of core.Grant values.
type grantSet uint8

var grantBits = map[core.Grant]grantSet{
	core.GrantReview:     1 << 0,
	core.GrantTranscript: 1 << 1,
	core.GrantSession:    1 << 2,
	core.GrantOperator:   1 << 3,
}

// everyGrant is the set of all four grants.
const everyGrant grantSet = 1<<4 - 1

// allGrants lists the grants in a stable order.
var allGrants = []core.Grant{core.GrantReview, core.GrantTranscript, core.GrantSession, core.GrantOperator}

// autoAllowed bounds what each automatic source may confer: an addressed
// turn never confers operator or transcript access, and transcript access is
// only ever granted explicitly (plan §6.12).
var autoAllowed = map[string]grantSet{
	core.GrantSourceAddressed: grantBits[core.GrantSession] | grantBits[core.GrantReview],
	core.GrantSourceCreator:   grantBits[core.GrantReview] | grantBits[core.GrantOperator] | grantBits[core.GrantSession],
}

func (s grantSet) has(g core.Grant) bool { return s&grantBits[g] != 0 }

func (s grantSet) list() []core.Grant {
	var out []core.Grant
	for _, g := range allGrants {
		if s.has(g) {
			out = append(out, g)
		}
	}
	return out
}

// parseGrants converts a list to a set; unknown values are an error.
func parseGrants(gs []core.Grant) (grantSet, error) {
	var s grantSet
	for _, g := range gs {
		b, ok := grantBits[g]
		if !ok {
			return 0, fmt.Errorf("unknown grant %q (want review, transcript, session or operator)", g)
		}
		s |= b
	}
	return s, nil
}
