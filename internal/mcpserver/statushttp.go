package mcpserver

import (
	"context"
	"net/http"
	"sort"

	"github.com/modelcontextprotocol/go-sdk/auth"

	"artex-mcp/internal/core"
	"artex-mcp/internal/status"
)

// handleStatusHTML serves GET /status, filtered to the caller's tasks.
func (s *Server) handleStatusHTML(w http.ResponseWriter, r *http.Request) {
	p, ok := s.statusPrincipal(w, r)
	if !ok {
		return
	}
	v := s.buildStatusView(r.Context(), p)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = status.WriteHTML(w, v)
}

// handleStatusJSON serves GET /status.json.
func (s *Server) handleStatusJSON(w http.ResponseWriter, r *http.Request) {
	p, ok := s.statusPrincipal(w, r)
	if !ok {
		return
	}
	v := s.buildStatusView(r.Context(), p)
	w.Header().Set("Content-Type", "application/json")
	_ = status.WriteJSON(w, v)
}

// statusPrincipal re-resolves the caller from the verified token; a revoked
// token (gone between the middleware and here) gets 403.
func (s *Server) statusPrincipal(w http.ResponseWriter, r *http.Request) (core.Principal, bool) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return core.Principal{}, false
	}
	ti := auth.TokenInfoFromContext(r.Context())
	if ti == nil || ti.UserID == "" {
		http.Error(w, "forbidden", http.StatusForbidden)
		return core.Principal{}, false
	}
	p, ok := s.deps.Access.Principal(ti.UserID)
	if !ok {
		http.Error(w, "forbidden", http.StatusForbidden)
		return core.Principal{}, false
	}
	return p, true
}

func (s *Server) buildStatusView(ctx context.Context, p core.Principal) status.View {
	v := status.View{
		Now:       s.now().UTC(),
		Version:   s.deps.Version,
		Principal: p.ID,
	}
	if s.deps.Health != nil {
		v.Health = s.deps.Health(ctx)
	}
	snap := s.deps.Broker.Status(p)
	v.AttachedLabels = snap.AttachedLabels
	v.Leases = snap.Leases
	candidates := map[int64]bool{}
	for _, t := range snap.Pending {
		v.Pending = append(v.Pending, status.PendingTurn{Session: t.Session, TaskID: t.TaskID, Role: string(t.Role), State: t.State, WaitingSecs: t.WaitingSecs})
		candidates[t.TaskID] = true
	}
	for _, rt := range snap.Routes {
		v.Routes = append(v.Routes, status.Route{TaskID: rt.TaskID, Role: string(rt.Role), Route: rt.Route, OnAbsent: rt.OnAbsent})
		candidates[rt.TaskID] = true
	}

	// Candidate tasks for per-task audit lines: the caller's explicit grants
	// plus whatever the broker already shows (covers wildcard grants too).
	for _, g := range []core.Grant{core.GrantReview, core.GrantSession, core.GrantOperator} {
		if all, ids := s.deps.Access.Tasks(p.ID, g); !all {
			for _, id := range ids {
				candidates[id] = true
			}
		}
	}

	if s.deps.Audit == nil {
		return v
	}
	if sum, err := s.deps.Audit.Summary(ctx); err == nil {
		v.Retention = sum.Retention.String()
		v.Oldest, v.Newest = sum.Oldest, sum.Newest
		v.Turns, v.Actions = sum.Turns, sum.Actions
		if sum.CleanupErr != nil {
			v.CleanupErr = sum.CleanupErr.Error()
		}
	}
	ids := make([]int64, 0, len(candidates))
	for id := range candidates {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	for _, id := range ids {
		st, err := s.deps.Audit.TaskStats(ctx, id)
		if err != nil || st.Turns == 0 && st.Actions == 0 {
			continue
		}
		v.Tasks = append(v.Tasks, status.TaskLine{
			TaskID:           id,
			Turns:            st.Turns,
			ByRoute:          st.ByRoute,
			ByOutcome:        st.ByOutcome,
			PromptTokens:     st.PromptTokens,
			CompletionTokens: st.CompletionTokens,
			Actions:          st.Actions,
			DeniedActions:    st.DeniedActions,
			PartialBefore:    st.PartialBefore,
		})
	}
	return v
}
