// Package session parses the X-Artex-Session header ARTEX sends with every
// model-port request into a structured identity. The formats are fixed by
// ARTEX (BUILD-SPEC §2); an unrecognised value parses to RoleUnknown so the
// model port can refuse it on an agent route.
package session

import (
	"strconv"
	"strings"

	"artex-mcp/internal/core"
)

// ID is a parsed X-Artex-Session value.
type ID struct {
	Raw           string    // the original header value, verbatim
	Role          core.Role // RoleUnknown when the value is not recognised
	ExplorationID int64     // the E in exp<E>-…; 0 for conv/conntest/unknown
	IntentID      int64     // worker intent id (exp<E>-worker-i<I>)
	MainSeg       int       // main-agent segment (exp<E>-main-s<N>); 0 for plain -main
	BtwID         string    // side-question id (exp<E>-btw-<id>), a free string
	ConvID        string    // chat-conversation id (conv-<id>)
}

// TaskBound reports whether the session belongs to an ARTEX exploration (and so
// can be mapped to a task). conv, conntest and unknown sessions are not.
func (id ID) TaskBound() bool {
	switch id.Role {
	case core.RoleGoals, core.RolePlanner, core.RoleWorker,
		core.RoleMainAgent, core.RoleCompactor, core.RoleBtw:
		return true
	default:
		return false
	}
}

// Parse decodes a raw X-Artex-Session value. It never errors: an unrecognised
// value yields ID{Raw: raw, Role: RoleUnknown}.
func Parse(raw string) ID {
	id := ID{Raw: raw}
	switch {
	case strings.HasPrefix(raw, "conv-"):
		id.Role = core.RoleConv
		id.ConvID = raw[len("conv-"):]
		return id
	case strings.HasPrefix(raw, "conntest-"):
		id.Role = core.RoleConnTest
		return id
	case strings.HasPrefix(raw, "exp"):
		return parseExp(raw, id)
	default:
		return ID{Raw: raw}
	}
}

func parseExp(raw string, id ID) ID {
	rest := raw[len("exp"):]
	dash := strings.IndexByte(rest, '-')
	if dash <= 0 {
		return ID{Raw: raw}
	}
	e, err := strconv.ParseInt(rest[:dash], 10, 64)
	if err != nil || e <= 0 {
		return ID{Raw: raw}
	}
	suffix := rest[dash+1:]
	id.ExplorationID = e
	switch {
	case suffix == "goals":
		id.Role = core.RoleGoals
	case suffix == "planner":
		id.Role = core.RolePlanner
	case suffix == "compactor":
		id.Role = core.RoleCompactor
	case suffix == "main":
		id.Role = core.RoleMainAgent
	case strings.HasPrefix(suffix, "main-s"):
		n, err := strconv.Atoi(suffix[len("main-s"):])
		if err != nil || n < 0 {
			return ID{Raw: raw}
		}
		id.Role = core.RoleMainAgent
		id.MainSeg = n
	case strings.HasPrefix(suffix, "worker-i"):
		i, err := strconv.ParseInt(suffix[len("worker-i"):], 10, 64)
		if err != nil || i <= 0 {
			return ID{Raw: raw}
		}
		id.Role = core.RoleWorker
		id.IntentID = i
	case strings.HasPrefix(suffix, "btw-"):
		bid := suffix[len("btw-"):]
		if bid == "" {
			return ID{Raw: raw}
		}
		id.Role = core.RoleBtw
		id.BtwID = bid
	default:
		return ID{Raw: raw}
	}
	return id
}
