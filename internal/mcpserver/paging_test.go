package mcpserver

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"artex-mcp/internal/broker"
	"artex-mcp/internal/config"
	"artex-mcp/internal/events"
	"artex-mcp/internal/session"
	"artex-mcp/test/fakeagent"
)

// rowSource is an events.Source over activity rows 1..n with long summaries.
type rowSource struct{ n int64 }

func (rowSource) Name() string { return "rows" }

func (rowSource) Snapshot(context.Context, int64) (int64, events.TaskState, []events.IntentState, error) {
	return 0, events.TaskState{Status: "running"}, nil, nil
}

func (r rowSource) Since(_ context.Context, _, after int64, limit int) ([]events.Activity, bool, error) {
	var out []events.Activity
	for id := after + 1; id <= r.n && len(out) < limit; id++ {
		out = append(out, events.Activity{ID: id, Kind: "tool_result", Tool: "Bash", Summary: strings.Repeat("x", 100)})
	}
	return out, after+int64(len(out)) < r.n, nil
}

var (
	rowRE    = regexp.MustCompile(`(?m)^  #(\d+) `)
	cursorRE = regexp.MustCompile(`(?m)^cursor: (\S+)$`)
	beforeRE = regexp.MustCompile(`(?m)^more: pass before=(\d+) to page back$`)
)

func rowIDs(t *testing.T, out string) []int64 {
	t.Helper()
	var ids []int64
	for _, m := range rowRE.FindAllStringSubmatch(out, -1) {
		id, err := strconv.ParseInt(m[1], 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	return ids
}

// wantEach checks that got is from..to, each once, in the given order.
func wantEach(t *testing.T, got []int64, from, to int64) {
	t.Helper()
	step := int64(1)
	if from > to {
		step = -1
	}
	for i, id := 0, from; ; i, id = i+1, id+step {
		if i >= len(got) || got[i] != id {
			t.Fatalf("rows delivered %v…: row %d is missing, repeated or out of order", got[:min(len(got), i+1)], id)
		}
		if id == to {
			if len(got) != i+1 {
				t.Fatalf("rows past %d delivered: %v", to, got[i+1:])
			}
			return
		}
	}
}

// An events page larger than the view limit delivers the rows that fit,
// whole, with a cursor that resumes after the last of them: polling on
// delivers every row exactly once.
func TestEventsPagesNeverSkipRows(t *testing.T) {
	for _, limit := range []int{1000, 5000, 20000} {
		t.Run(strconv.Itoa(limit), func(t *testing.T) {
			s := &Server{cfg: &config.Config{Brain: config.Brain{ViewChars: limit}}, events: events.New(events.Options{Key: []byte("k")})}
			src := &rowSource{}
			res, err := s.events.Poll(t.Context(), src, "p", 1, "", 0)
			if err != nil {
				t.Fatal(err)
			}
			src.n = 450 // more than one engine page of 200 rows
			var got []int64
			for range 450 {
				if res, err = s.events.Poll(t.Context(), src, "p", 1, res.Cursor, 0); err != nil {
					t.Fatal(err)
				}
				if len(res.Activities) == 0 {
					break
				}
				out, err := s.fitEvents(res)
				if err != nil {
					t.Fatal(err)
				}
				if len(out) > limit || strings.Contains(out, "output capped") {
					t.Fatalf("a page of %d characters, limit %d:\n%s", len(out), limit, out)
				}
				ids := rowIDs(t, out)
				m := cursorRE.FindStringSubmatch(out)
				if len(ids) == 0 || m == nil {
					t.Fatalf("a page without rows or cursor:\n%s", out)
				}
				got = append(got, ids...)
				res.Cursor = m[1]
			}
			wantEach(t, got, 1, 450)
		})
	}
}

// The cap keeps a page's paging lines whole. An oversized page that was not
// fitted keeps every row, its longest lines shortened; when even short lines
// cannot fit, the cap says how many lines it left out.
func TestCapKeepsPagingLines(t *testing.T) {
	r := events.Result{Status: events.StatusOK, Source: "sample", More: true, Cursor: "next-page"}
	for i := 1; i <= 200; i++ {
		r.Activities = append(r.Activities, events.Activity{ID: int64(i), Kind: "event", Tool: "example", Summary: strings.Repeat("x", 100)})
	}
	page := renderEvents(r)
	for _, tc := range []struct {
		limit int
		rows  int
		note  string
	}{
		{20000, 200, "long lines were shortened, and every row is shown"},
		{1000, -1, "line(s) were left out here"},
	} {
		s := &Server{cfg: &config.Config{Brain: config.Brain{ViewChars: tc.limit}}}
		out := s.cap(page)
		if len(out) > tc.limit || !strings.HasSuffix(out, "\ncursor: next-page") || !strings.Contains(out, tc.note) {
			t.Errorf("limit %d: %d characters:\n%s", tc.limit, len(out), out)
		}
		if n := len(rowIDs(t, out)); tc.rows > 0 && n != tc.rows {
			t.Errorf("limit %d: %d rows shown, want %d", tc.limit, n, tc.rows)
		}
	}
	// A result without paging lines is cut at a line boundary.
	s := &Server{cfg: &config.Config{Brain: config.Brain{ViewChars: 1000}}}
	out := s.cap(strings.Repeat("line ü\n", 400))
	if len(out) > 1000 || !strings.Contains(out, "line ü\n… (output capped at 1000 characters; narrow the query)") {
		t.Errorf("plain text cut:\n%s", out)
	}
}

// artex_activity pages back without a gap: a page larger than the view
// limit delivers its newest rows, and before= continues from the oldest row
// delivered.
func TestActivityPagesNeverSkipRows(t *testing.T) {
	rig := newRig(t)
	rig.artex.serveLists(fakeLists{History: 1200})
	a := rig.connect(t, "tok-codex")
	args := map[string]any{"task": 1, "limit": 500}
	var got []int64
	for range 100 {
		res, err := a.Call(t.Context(), "artex_activity", args)
		if err != nil || res.IsError {
			t.Fatalf("artex_activity: %v %+v", err, res)
		}
		if len(res.Text) > 20000 || strings.Contains(res.Text, "output capped") {
			t.Fatalf("a page of %d characters:\n%s", len(res.Text), res.Text)
		}
		ids := rowIDs(t, res.Text)
		for i := len(ids) - 1; i >= 0; i-- { // pages are oldest first
			got = append(got, ids[i])
		}
		m := beforeRE.FindStringSubmatch(res.Text)
		if m == nil {
			break
		}
		args["before"], _ = strconv.Atoi(m[1])
	}
	wantEach(t, got, 1200, 1)
}

// Lists without paging state how many rows they show when the view limit
// holds some back, and keep the line that says what to do next.
func TestListsSayWhatTheyHoldBack(t *testing.T) {
	rig := newRigCfg(t, nil, func(c *config.Config) { c.Brain.ViewChars = 4000 })
	rig.artex.serveLists(fakeLists{Nodes: 200, NodesTotal: 350, Exchanges: 100, ExchangeTotal: 900})
	a := rig.connect(t, "tok-codex")
	for _, tc := range []struct {
		tool string
		args map[string]any
		head *regexp.Regexp
		more string
	}{
		{"artex_graph", map[string]any{"task": 1}, regexp.MustCompile(`^(\d+) of 350 node\(s\), newest first:`), "node(s) not shown: narrow with kind, state or text"},
		{"artex_traffic", map[string]any{"task": 1}, regexp.MustCompile(`^(\d+) of 900 exchange\(s\); fetch one with exchange=<id>:`), "exchange(s) not shown: narrow with host, method, path, status or q"},
	} {
		res, err := a.Call(t.Context(), tc.tool, tc.args)
		if err != nil || res.IsError {
			t.Fatalf("%s: %v %+v", tc.tool, err, res)
		}
		m := tc.head.FindStringSubmatch(res.Text)
		rows := strings.Count(res.Text, "\n  ")
		if len(res.Text) > 4000 || m == nil || m[1] != strconv.Itoa(rows) || !strings.Contains(res.Text, "\nmore: "+fmt.Sprint(map[string]int{"artex_graph": 350, "artex_traffic": 900}[tc.tool]-rows)+" "+tc.more) {
			t.Errorf("%s (%d characters, %d rows):\n%s", tc.tool, len(res.Text), rows, res.Text)
		}
	}
}

// brain_next lists the claimable sessions that fit the view limit (the
// broker lists at most 10), counts the rest, and keeps its NEXT line.
func TestBrainNextFitsTheViewLimit(t *testing.T) {
	var brk *broker.Broker
	rig := newRigCfg(t, func(d *Deps) { brk = d.Broker }, func(c *config.Config) { c.Brain.ViewChars = 1000 })
	req := turnRequest(t, 1, 10, "go on")
	for i := range 12 {
		brk.Register(broker.RegisterReq{Session: session.Parse(fmt.Sprintf("exp101-worker-i%d", i+1)), TaskID: 1, Route: "agent",
			OnAbsent: "wait", Request: req, ReqHash: "h", IntentTitle: strings.Repeat("enumerate the target ", 6)})
	}
	a := rig.connect(t, "tok-codex")
	res, err := a.Next(t.Context(), 1, 0)
	if err != nil || res.IsError {
		t.Fatalf("brain_next: %v %+v", err, res)
	}
	shown := len(fakeagent.ParseNext(res.Text))
	if len(res.Text) > 1000 || shown == 0 || shown == 10 ||
		!strings.HasPrefix(res.Text, fmt.Sprintf("%d of 10 claimable session(s):", shown)) ||
		!strings.Contains(res.Text, fmt.Sprintf("\nmore: %d session(s) not shown", 10-shown)) ||
		!strings.HasSuffix(res.Text, "\nNEXT: brain_claim(session) to take a lease and read the turn") {
		t.Errorf("brain_next (%d characters, %d sessions):\n%s", len(res.Text), shown, res.Text)
	}
}
