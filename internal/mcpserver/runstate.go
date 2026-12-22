package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"artex-mcp/internal/artexapi"
	"artex-mcp/internal/core"
	"artex-mcp/internal/session"
)

// checkRunningAfter is how long a tool call may run before brain_wait checks
// in ARTEX that the session can still get a turn.
const checkRunningAfter = 15 * time.Second

// The states in which ARTEX runs no worker for an intent, and no planner or
// worker for a task. A paused run is cancelled; resuming starts a new one,
// whose first turn brain_next offers.
var (
	overIntentStates = []string{"paused", "done", "blocked", "exhausted", "stopped", "deleted"}
	overTaskStates   = []string{"paused", "done", "failed", "timeout"}
)

// runState asks ARTEX whether a planner or worker session whose tool call is
// still running can get another turn. over says why it cannot; note is a hint
// that it may not. Both are empty when all is well, for the other roles (the
// main agent also answers on a finished task) and when ARTEX cannot be read:
// the agent then keeps waiting, as it would for a slow tool.
func (s *Server) runState(ctx context.Context, p core.Principal, id session.ID, task int64) (over, note string) {
	if id.Role != core.RolePlanner && id.Role != core.RoleWorker {
		return "", ""
	}
	t, err := s.deps.API.GetTask(ctx, task)
	if err != nil {
		return "", ""
	}
	if t.Paused {
		return fmt.Sprintf("task %d is paused in ARTEX", task), ""
	}
	if slices.Contains(overTaskStates, t.Status) {
		return fmt.Sprintf("task %d is %s in ARTEX", task, t.Status), ""
	}
	if id.Role == core.RoleWorker {
		if st := s.intentState(ctx, task, id.IntentID); slices.Contains(overIntentStates, st) {
			return fmt.Sprintf("intent %d is %s in ARTEX", id.IntentID, st), ""
		}
	} else if t.Planning != nil && t.Planning.State != "" && t.Planning.State != "active" {
		note = fmt.Sprintf("ARTEX's planner is %s; its next round may be a while. You can release the session: brain_next offers the round when it comes", t.Planning.State)
	}
	if to := s.movedTo(ctx, p, id.Role, task); to != "" {
		note = fmt.Sprintf("the %s role now goes to %s; if no turn comes when the tool ends, release the session", id.Role, to)
	}
	return "", note
}

// intentState returns an intent's state, or "" when it cannot be told. The API
// lists the newest 200 intents; the database, when configured, has them all.
func (s *Server) intentState(ctx context.Context, task, intent int64) string {
	if s.deps.DB != nil {
		if n, err := s.deps.DB.Node(ctx, task, intent); err == nil {
			return n.State
		}
	}
	page, err := s.deps.API.Nodes(ctx, task, artexapi.NodeQuery{Kinds: []string{"intent"}, Size: 200})
	if err != nil {
		return ""
	}
	for _, n := range page.Items {
		if int64(n.ID) == intent {
			return n.State
		}
	}
	return ""
}

// movedTo names where a role's next turns go when that is no longer p: an
// override or ARTEX's own choice of model points elsewhere. "" means p, or
// unknown.
func (s *Server) movedTo(ctx context.Context, p core.Principal, role core.Role, task int64) string {
	route, _, _ := s.deps.Broker.RouteFor(task, role)
	raw, err := s.deps.API.TaskLLMResolution(ctx, task)
	if err != nil {
		return ""
	}
	var roles map[core.Role]struct {
		Name      string `json:"name"`
		Model     string `json:"model"`
		Available bool   `json:"available"`
	}
	if json.Unmarshal(raw, &roles) != nil {
		return ""
	}
	r := roles[role]
	if !r.Available || r.Model == "" {
		return ""
	}
	toAgent := r.Model == core.RouteAgent || strings.HasPrefix(r.Model, core.RouteAgentPrefix)
	if !toAgent && r.Model != core.RouteUpstream {
		return fmt.Sprintf("ARTEX's LLM profile %q (model %s), past artex-mcp", oneLine(r.Name, 60), oneLine(r.Model, 60))
	}
	if route == "" { // as the model port resolves it
		route = core.RouteUpstream
		if toAgent && s.cfg.Routing.AgentRoles[role] == core.RouteAgent {
			route = r.Model
		}
	}
	if route == core.RouteUpstream {
		return "the upstream provider"
	}
	if label, ok := strings.CutPrefix(route, core.RouteAgentPrefix); ok && label != p.Label {
		return "agent " + label
	}
	return ""
}
