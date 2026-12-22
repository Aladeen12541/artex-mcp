package mcpserver

import (
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// registerTools registers every plan §7 tool. artex_sql is registered only
// when review.sql_enabled, and artex_transcript only when a transcripts
// directory is configured (plan decision 2, §6.9); everything else is always
// registered and authorized per call.
func (s *Server) registerTools(srv *mcp.Server) {
	s.tools = map[string]bool{}
	s.registerBrain(srv)
	s.registerObserve(srv)
	s.registerOperate(srv)
}

// --- shared annotation helpers ---------------------------------------------

func readOnly() *mcp.ToolAnnotations   { return &mcp.ToolAnnotations{ReadOnlyHint: true} }
func idempotent() *mcp.ToolAnnotations { return &mcp.ToolAnnotations{IdempotentHint: true} }

func destructive() *mcp.ToolAnnotations {
	t := true
	return &mcp.ToolAnnotations{DestructiveHint: &t}
}

// waitDur converts an optional wait_s (seconds) to a duration; the broker and
// the events engine cap it at max_wait (≤40s).
func waitDur(p *int) time.Duration {
	if p == nil || *p < 0 {
		return 0
	}
	return time.Duration(*p) * time.Second
}

func derefInt(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}
