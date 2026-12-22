package mcpserver

import (
	"context"
	"errors"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"artex-mcp/internal/artexapi"
	"artex-mcp/internal/core"
	"artex-mcp/internal/session"
)

// Decision codes for audit records.
const (
	decAllow = "allow"
	decDeny  = "deny"
)

// Enumerated outcome codes (plan §6.8: never free text).
const (
	outOK          = "ok"
	outDenied      = "denied"
	outInvalid     = "invalid_input"
	outNotFound    = "not_found"
	outConflict    = "conflict"
	outBadRequest  = "bad_request"
	outUpstream    = "upstream_error"
	outRateLimited = "rate_limited"
	outUnavailable = "unavailable"
	outGateOff     = "gate_disabled"
	outError       = "error"
)

// errAuth is returned when the token is unknown or was revoked between the
// middleware and the handler.
var errAuth = errors.New("authentication required: the token is unknown or was revoked; reconnect with a valid token")

// principal re-resolves the caller from the verified TokenInfo on every call,
// so a revocation takes effect immediately (plan decision 1).
func (s *Server) principal(req *mcp.CallToolRequest) (core.Principal, error) {
	if req == nil || req.Extra == nil || req.Extra.TokenInfo == nil || req.Extra.TokenInfo.UserID == "" {
		return core.Principal{}, errAuth
	}
	p, ok := s.deps.Access.Principal(req.Extra.TokenInfo.UserID)
	if !ok {
		return core.Principal{}, errAuth
	}
	return p, nil
}

// record writes one authorization decision. It never carries free text. The
// decision stands whether or not the client is still there, so the write does
// not end with the request.
func (s *Server) record(ctx context.Context, pid, op string, task int64, decision, outcome string) {
	if s.deps.Recorder == nil {
		return
	}
	err := s.deps.Recorder.RecordAction(context.WithoutCancel(ctx), core.ActionRecord{
		TS:          s.now().UTC(),
		PrincipalID: pid,
		Operation:   op,
		TaskID:      task,
		Decision:    decision,
		Outcome:     outcome,
	})
	if err != nil {
		s.log.Warn("the audit record of a tool call was not written", "op", op, "principal", pid, "task", task, "err", err)
	}
}

// require checks that p holds grant g on task; on failure it records the deny
// and returns a tool-level error. ok=false means the caller should return err.
func (s *Server) require(ctx context.Context, p core.Principal, op string, task int64, g core.Grant) error {
	if task <= 0 {
		s.record(ctx, p.ID, op, task, decDeny, outInvalid)
		return errors.New("a valid task id is required")
	}
	if !s.deps.Access.Has(p.ID, task, g) {
		s.record(ctx, p.ID, op, task, decDeny, outDenied)
		return grantError(g, task)
	}
	return nil
}

func grantError(g core.Grant, task int64) error {
	switch g {
	case core.GrantReview:
		return errf("access denied: you do not hold review access on task %d (ask an operator to route an agent to it or run `token grant`)", task)
	case core.GrantSession:
		return errf("access denied: you do not hold session access on task %d", task)
	case core.GrantOperator:
		return errf("access denied: you do not hold operator access on task %d (only a task's creator or an explicit grant can operate it)", task)
	case core.GrantTranscript:
		return errf("access denied: you do not hold transcript access on task %d", task)
	default:
		return errf("access denied on task %d", task)
	}
}

// taskOfSession best-effort resolves a session id to its task for auditing.
func (s *Server) taskOfSession(ctx context.Context, sessionID string) int64 {
	id := session.Parse(sessionID)
	if !id.TaskBound() || id.ExplorationID <= 0 {
		return 0
	}
	t, ok, err := s.deps.Resolver.TaskForExploration(ctx, id.ExplorationID)
	if err != nil || !ok {
		return 0
	}
	return t
}

// outcomeFor maps an ARTEX API error to an enumerated outcome code.
func outcomeFor(err error) string {
	if err == nil {
		return outOK
	}
	switch artexapi.StatusOf(err) {
	case 0:
		return outError
	case 400, 422:
		return outBadRequest
	case 401, 403:
		return outDenied
	case 404:
		return outNotFound
	case 409:
		return outConflict
	case 429:
		return outRateLimited
	case 503:
		return outUnavailable
	default:
		return outUpstream
	}
}
