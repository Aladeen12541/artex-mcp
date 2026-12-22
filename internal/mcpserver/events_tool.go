package mcpserver

import (
	"context"
	"errors"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"artex-mcp/internal/core"
	"artex-mcp/internal/events"
)

type artexEventsIn struct {
	Task   int64  `json:"task" jsonschema:"the task id"`
	Cursor string `json:"cursor,omitempty" jsonschema:"the opaque cursor from a previous call; omit for a baseline"`
	WaitS  *int   `json:"wait_s,omitempty" jsonschema:"long-poll up to this many seconds (capped at 40)"`
}

func (s *Server) artexEvents(ctx context.Context, req *mcp.CallToolRequest, in artexEventsIn) (*mcp.CallToolResult, any, error) {
	p, err := s.principal(req)
	if err != nil {
		return fail(err)
	}
	if err := s.require(ctx, p, "artex_events", in.Task, core.GrantReview); err != nil {
		return fail(err)
	}
	res, err := s.events.Poll(ctx, eventsSource{api: s.deps.API}, p.ID, in.Task, in.Cursor, waitDur(in.WaitS))
	if err != nil {
		s.record(ctx, p.ID, "artex_events", in.Task, decAllow, outError)
		return fail(err)
	}
	// Access may have been withdrawn during the wait (plan §6.12).
	if _, err := s.principal(req); err != nil {
		s.record(ctx, p.ID, "artex_events", in.Task, decDeny, outDenied)
		return fail(err)
	}
	if err := s.require(ctx, p, "artex_events", in.Task, core.GrantReview); err != nil {
		return fail(err)
	}
	out, err := s.fitEvents(res)
	if err != nil {
		s.record(ctx, p.ID, "artex_events", in.Task, decAllow, outError)
		return fail(errors.New("artex_events could not page this answer; poll again with the same cursor"))
	}
	outcome := outOK
	if res.Status == events.StatusStale { // ARTEX could not be read: not an answer
		outcome = outUnavailable
	}
	s.record(ctx, p.ID, "artex_events", in.Task, decAllow, outcome)
	return s.text(out)
}

// fitEvents renders res within the view limit. The activity rows that do not
// fit are held back, and the cursor resumes after the last row delivered, so
// the next poll brings them.
func (s *Server) fitEvents(res events.Result) (string, error) {
	var err error
	out := fitRows(s.viewCap(), len(res.Activities), func(n int) string {
		r, terr := s.events.Truncate(res, n)
		if terr != nil {
			err = terr
		}
		return renderEvents(r)
	})
	return out, err
}

func renderEvents(r events.Result) string {
	var l lines
	l.add("status: %s · observed %s · source %s", r.Status, r.ObservedAt.Format(time.RFC3339), r.Source)
	if r.Note != "" {
		l.add("note: %s", r.Note)
	}
	if r.Status != events.StatusStale {
		l.add("task: %s%s · goals %d/%d · findings %d · in-flight %d", r.Task.Status,
			pausedWord(r.Task.Paused, r.Task.Queued), r.Task.GoalsMet, r.Task.GoalsTotal, r.Task.Findings, r.Task.InFlight)
	}
	if r.IntentsChanged {
		l.add("intents changed (%d):", len(r.Intents))
		for _, in := range r.Intents {
			l.add("  #%d %s", in.ID, in.State)
		}
	}
	if len(r.Activities) > 0 {
		more := ""
		if r.More {
			more = " (more available; poll again)"
		}
		l.add("activity (%d)%s:", len(r.Activities), more)
		for _, a := range r.Activities {
			l.add("  #%d %s %s%s %s", a.ID, a.Kind, a.Tool, errWord(a.IsError), oneLine(a.Summary, 100))
		}
	} else if r.Status == events.StatusOK {
		l.add("activity: none new")
	}
	if r.Cursor != "" {
		l.add("cursor: %s", r.Cursor)
	}
	return l.String()
}

// artexTime parses an ARTEX timestamp string (RFC3339); zero on failure.
func artexTime(s string) (time.Time, bool) {
	if s == "" {
		return time.Time{}, false
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04:05Z07:00"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}
