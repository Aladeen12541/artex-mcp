package mcpserver

import (
	"context"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"artex-mcp/internal/core"
	"artex-mcp/internal/review"
)

type artexReviewIn struct {
	Task    int64  `json:"task" jsonschema:"the task id"`
	Intent  *int64 `json:"intent,omitempty" jsonschema:"narrow the write-up note to one intent"`
	Session string `json:"session,omitempty" jsonschema:"narrow the write-up note to one session"`
}

func (s *Server) artexReview(ctx context.Context, req *mcp.CallToolRequest, in artexReviewIn) (*mcp.CallToolResult, any, error) {
	p, err := s.principal(req)
	if err != nil {
		return fail(err)
	}
	if err := s.require(ctx, p, "artex_review", in.Task, core.GrantReview); err != nil {
		return fail(err)
	}
	data := newReviewData(s.deps.API, s.deps.DB)
	rep, err := s.review.Compute(ctx, data, in.Task)
	if err != nil {
		s.record(ctx, p.ID, "artex_review", in.Task, decAllow, outError)
		return fail(err)
	}
	s.record(ctx, p.ID, "artex_review", in.Task, decAllow, outOK)
	return s.text(renderReview(rep, in, data))
}

// activityChecks are the review checks computed over the activity scan.
var activityChecks = map[string]bool{"errors_heavy": true, "tokens_by_role": true}

// renderReview prints the report. What data read adds the activity coverage, the
// window the activity checks cover, and what a check's list left out.
func renderReview(rep review.Report, in artexReviewIn, data *reviewData) string {
	scan := data.scan
	pass, warn, fail, skip := rep.Counts()
	var l lines
	l.add("REVIEW task %d — pass %d · warn %d · fail %d · skip %d", rep.TaskID, pass, warn, fail, skip)
	if in.Intent != nil && *in.Intent > 0 {
		l.add("(checks are task-level; drill into intent %d with artex_activity intent=%d)", *in.Intent, *in.Intent)
	} else if in.Session != "" {
		l.add("(checks are task-level; drill into session %q with artex_activity session=%s)", in.Session, in.Session)
	}
	for _, c := range rep.Checks {
		summary := c.Summary
		if scan != nil && activityChecks[c.ID] && c.Status != review.Skip {
			// The window is stated here, so the engine's generic wording goes.
			summary = strings.TrimSuffix(summary, " in the recent window") + " (" + scan.window() + ")"
		}
		if note := data.notes[c.ID]; note != "" {
			summary += " (" + note + ")"
		}
		l.add("[%s] %s — %s%s", strings.ToUpper(c.Status), c.Title, summary, idsSuffix(c.IDs))
	}
	if scan != nil {
		l.add("activity: %s", scan.coverage())
	}
	return l.String()
}

func idsSuffix(ids []int64) string {
	if len(ids) == 0 {
		return ""
	}
	parts := make([]string, 0, len(ids))
	limit := ids
	if len(limit) > 30 {
		limit = limit[:30]
	}
	for _, id := range limit {
		parts = append(parts, fmt.Sprintf("%d", id))
	}
	s := "  ids: " + strings.Join(parts, ",")
	if len(ids) > 30 {
		s += fmt.Sprintf(" (+%d more)", len(ids)-30)
	}
	return s
}
