package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"artex-mcp/internal/artexapi"
	"artex-mcp/internal/artexdb"
	"artex-mcp/internal/core"
)

// registerObserve registers the read-only tools (plan §7.2). artex_sql is
// registered only when review.sql_enabled; artex_transcript only when a
// transcripts directory is configured (plan decision 2, §6.9).
func (s *Server) registerObserve(srv *mcp.Server) {
	addTool(s, srv, &mcp.Tool{Name: "artex_tasks", Description: descArtexTasks, Annotations: readOnly()}, s.artexTasks)
	addTool(s, srv, &mcp.Tool{Name: "artex_task", Description: descArtexTask, Annotations: readOnly()}, s.artexTask)
	addTool(s, srv, &mcp.Tool{Name: "artex_graph", Description: descArtexGraph, Annotations: readOnly()}, s.artexGraph)
	addTool(s, srv, &mcp.Tool{Name: "artex_node", Description: descArtexNode, Annotations: readOnly()}, s.artexNode)
	addTool(s, srv, &mcp.Tool{Name: "artex_activity", Description: descArtexActivity, Annotations: readOnly()}, s.artexActivity)
	addTool(s, srv, &mcp.Tool{Name: "artex_events", Description: descArtexEvents, Annotations: readOnly()}, s.artexEvents)
	addTool(s, srv, &mcp.Tool{Name: "artex_findings", Description: descArtexFindings, Annotations: readOnly()}, s.artexFindings)
	addTool(s, srv, &mcp.Tool{Name: "artex_traffic", Description: descArtexTraffic, Annotations: readOnly()}, s.artexTraffic)
	addTool(s, srv, &mcp.Tool{Name: "artex_review", Description: descArtexReview, Annotations: readOnly()}, s.artexReview)
	if s.cfg.Review.SQLEnabled {
		addTool(s, srv, &mcp.Tool{Name: "artex_sql", Description: descArtexSQL, Annotations: readOnly()}, s.artexSQL)
	}
	if s.cfg.Artex.TranscriptsDir != "" {
		addTool(s, srv, &mcp.Tool{Name: "artex_transcript", Description: descArtexTranscript, Annotations: readOnly()}, s.artexTranscript)
	}
}

// visibleSet returns the tasks the principal may see (review or session). all
// is true when a wildcard grant covers every task.
func (s *Server) visibleSet(pid string) (all bool, set map[int64]bool) {
	set = map[int64]bool{}
	for _, g := range []core.Grant{core.GrantReview, core.GrantSession} {
		a, ids := s.deps.Access.Tasks(pid, g)
		if a {
			return true, nil
		}
		for _, id := range ids {
			set[id] = true
		}
	}
	return false, set
}

// --- artex_tasks ------------------------------------------------------------

type artexTasksIn struct {
	Query  string `json:"query,omitempty" jsonschema:"substring filter on name or goal"`
	Status string `json:"status,omitempty" jsonschema:"only tasks with this status (created|running|paused|done|failed)"`
}

func (s *Server) artexTasks(ctx context.Context, req *mcp.CallToolRequest, in artexTasksIn) (*mcp.CallToolResult, any, error) {
	p, err := s.principal(req)
	if err != nil {
		return fail(err)
	}
	list, err := s.deps.API.ListTasks(ctx, 0)
	if err != nil {
		s.record(ctx, p.ID, "artex_tasks", 0, decAllow, outcomeFor(err))
		return fail(apiError(err))
	}
	all, set := s.visibleSet(p.ID)
	q := strings.ToLower(in.Query)
	var l lines
	n := 0
	for _, t := range list.Tasks {
		if !all && !set[int64(t.ID)] {
			continue
		}
		if in.Status != "" && t.Status != in.Status {
			continue
		}
		if q != "" && !strings.Contains(strings.ToLower(t.Name+" "+t.Goal), q) {
			continue
		}
		n++
		l.add("#%s %q · %s · goals %d/%d · findings %s · %s", t.ID, oneLine(t.Name, 60), t.Status,
			t.GoalsMet, t.GoalsTotal, sevSummary(t.Findings), turboWord(t.Turbo))
	}
	s.record(ctx, p.ID, "artex_tasks", 0, decAllow, outOK)
	if n == 0 {
		return s.text("no tasks match (and you may only see tasks you hold a grant on)")
	}
	return s.textf("%d task(s):\n%s", n, l.String())
}

// --- artex_task -------------------------------------------------------------

type artexTaskIn struct {
	Task     int64    `json:"task" jsonschema:"the task id"`
	Sections []string `json:"sections,omitempty" jsonschema:"subset of: status, goals, intents, findings, approvals, routes, llm, coverage"`
}

func (s *Server) artexTask(ctx context.Context, req *mcp.CallToolRequest, in artexTaskIn) (*mcp.CallToolResult, any, error) {
	p, err := s.principal(req)
	if err != nil {
		return fail(err)
	}
	if err := s.require(ctx, p, "artex_task", in.Task, core.GrantReview); err != nil {
		return fail(err)
	}
	want := sectionSet(in.Sections, []string{"status", "goals", "intents", "findings", "approvals", "routes"})
	var l lines

	task, err := s.deps.API.GetTask(ctx, in.Task)
	if err != nil {
		s.record(ctx, p.ID, "artex_task", in.Task, decAllow, outcomeFor(err))
		return fail(apiError(err))
	}
	if want["status"] {
		l.add("TASK #%s %q", task.ID, task.Name)
		l.add("status: %s%s · goals %d/%d · in-flight %d · turbo %t · mode %s", task.Status,
			pausedWord(task.Paused, task.Queued), task.GoalsMet, task.GoalsTotal, task.InFlight, task.Turbo, orText(task.TaskMode, "goal"))
		l.add("findings: %s", sevSummary(task.Findings))
		l.add("tokens: in=%d out=%d cache_r=%d", task.Tokens.InputTokens, task.Tokens.OutputTokens, task.Tokens.CacheReadTokens)
		if task.Planning != nil {
			l.add("planner: %s%s", task.Planning.State, reasonSuffix(task.Planning.Reason))
		}
	}
	if want["goals"] {
		goals, gerr := s.deps.API.TaskGoals(ctx, in.Task)
		if gerr != nil {
			l.add("%s", unavailable("goals", gerr))
		} else {
			l.add("goals (%d):", len(goals))
			for _, g := range goals {
				waived := ""
				if g.WaivedByOperator {
					waived = " [waived]"
				}
				l.add("  #%s [%s]%s %s", g.ID, g.State, waived, oneLine(g.Text, 100))
			}
		}
	}
	if want["intents"] {
		s.addIntents(ctx, &l, in.Task)
	}
	if want["findings"] {
		fs, ferr := s.deps.API.TaskFindings(ctx, in.Task)
		if ferr != nil {
			l.add("%s", unavailable("findings", ferr))
		} else {
			l.add("findings (%d):", len(fs))
			for _, f := range fs {
				l.add("  #%s [%s/%s] %s · %s · traffic %d", f.ID, f.Severity, f.Status, oneLine(f.Name, 70), orText(f.VerificationStatus, "unverified"), f.TrafficCount)
			}
		}
	}
	if want["approvals"] {
		if items, total, aerr := pendingApprovals(ctx, s.deps.API, in.Task, approvalPage); aerr != nil {
			l.add("%s", unavailable("pending approvals", aerr))
		} else {
			shown := ""
			if total > len(items) {
				shown = fmt.Sprintf(" (the newest %d shown)", len(items))
			}
			l.add("pending approvals: %d%s", total, shown)
			for _, it := range items {
				l.add("  #%s %s (agent %s) — human decision only", it.ID, it.ToolName, oneLine(it.AgentName, 40))
			}
		}
	}
	if want["routes"] {
		l.add("routes:")
		any := false
		for _, role := range core.RoutableRoles {
			if r, oa, ok := s.deps.Broker.RouteFor(in.Task, role); ok && (r != "" || oa != "") {
				l.add("  %s → %s%s", role, orDash(r), onAbsentSuffix(oa))
				any = true
			}
		}
		if !any {
			l.add("  (configured defaults apply)")
		}
	}
	if want["llm"] {
		if raw, lerr := s.deps.API.TaskLLMResolution(ctx, in.Task); lerr != nil {
			l.add("%s", unavailable("llm resolution", lerr))
		} else {
			l.add("llm resolution:\n%s", prettyJSON(raw))
		}
	}
	if want["coverage"] {
		if raw, cerr := s.deps.API.TaskCoverage(ctx, in.Task); cerr != nil {
			l.add("%s", unavailable("coverage", cerr))
		} else {
			l.add("coverage:\n%s", prettyJSON(raw))
		}
	}
	s.record(ctx, p.ID, "artex_task", in.Task, decAllow, outOK)
	return s.text(l.String())
}

// intentsShown is how many intents artex_task lists (the newest).
const intentsShown = 100

// addIntents lists the task's newest intents from the read-only database, or
// counts them by state from the API. Either way it says when the intents
// shown are not all of them, and when they could not be read.
func (s *Server) addIntents(ctx context.Context, l *lines, task int64) {
	dbFailed := false
	if s.deps.DB != nil {
		ins, err := s.deps.DB.Intents(ctx, task, nil, 0, intentsShown+1)
		dbFailed = err != nil
		if err == nil {
			more := len(ins) > intentsShown
			if more {
				ins = ins[:intentsShown]
			}
			byState := map[string]int{}
			for _, in := range ins {
				byState[in.State]++
			}
			count := fmt.Sprintf("%d", len(ins))
			if more {
				count = fmt.Sprintf("the newest %d; more not shown", len(ins))
			}
			l.add("intents (%s): %s", count, kvcounts(byState))
			for _, in := range ins {
				reason := in.BlockedReason
				if reason == "" {
					reason = in.DeleteReason
				}
				l.add("  #%d [%s] %s%s", in.ID, in.State, oneLine(in.Summary, 80), reasonSuffix(reason))
			}
			return
		}
	}
	// The API node list, when the database is not configured or failed.
	page, err := s.deps.API.Nodes(ctx, task, artexapi.NodeQuery{Kinds: []string{"intent"}, Size: intentsShown})
	if err != nil {
		l.add("%s", unavailable("intents", err))
		return
	}
	byState := map[string]int{}
	for _, n := range page.Items {
		byState[n.State]++
	}
	count := fmt.Sprintf("%d", len(page.Items))
	if page.Total > len(page.Items) {
		count = fmt.Sprintf("states of the newest %d of %d", len(page.Items), page.Total)
	}
	l.add("intents (%s): %s", count, kvcounts(byState))
	if dbFailed {
		l.add("  (the read-only database could not be read, so the intents are counted, not listed)")
	}
}

// unavailable is the line for a section ARTEX did not answer: the section is
// missing, not empty.
func unavailable(section string, err error) string {
	return fmt.Sprintf("%s: unavailable (%s)", section, apiError(err))
}

// --- artex_graph ------------------------------------------------------------

type artexGraphIn struct {
	Task  int64  `json:"task" jsonschema:"the task id"`
	Kind  string `json:"kind,omitempty" jsonschema:"comma-separated kinds: goal,intent,fact,finding,hint,digest"`
	State string `json:"state,omitempty" jsonschema:"comma-separated states"`
	Text  string `json:"text,omitempty" jsonschema:"full-text search"`
}

func (s *Server) artexGraph(ctx context.Context, req *mcp.CallToolRequest, in artexGraphIn) (*mcp.CallToolResult, any, error) {
	p, err := s.principal(req)
	if err != nil {
		return fail(err)
	}
	if err := s.require(ctx, p, "artex_graph", in.Task, core.GrantReview); err != nil {
		return fail(err)
	}
	nq := artexapi.NodeQuery{Text: in.Text, Size: 200}
	if in.Kind != "" {
		nq.Kinds = strings.Split(in.Kind, ",")
	}
	if in.State != "" {
		nq.States = strings.Split(in.State, ",")
	}
	page, err := s.deps.API.Nodes(ctx, in.Task, nq)
	if err != nil {
		s.record(ctx, p.ID, "artex_graph", in.Task, decAllow, outcomeFor(err))
		return fail(apiError(err))
	}
	s.record(ctx, p.ID, "artex_graph", in.Task, decAllow, outOK)
	rows := make([]string, len(page.Items))
	for i, n := range page.Items {
		rows[i] = fmt.Sprintf("  #%s %s [%s] %s", n.ID, n.Type, n.State, oneLine(payloadGist(n.Payload), 90))
	}
	return s.text(fitList(s.viewCap(), rows, page.Total, "node(s), newest first:", "node(s) not shown: narrow with kind, state or text"))
}

// --- artex_node -------------------------------------------------------------

type artexNodeIn struct {
	Task            int64 `json:"task" jsonschema:"the task id"`
	Node            int64 `json:"node" jsonschema:"the node id"`
	IncludeActivity bool  `json:"include_activity,omitempty" jsonschema:"include the node's last 40 activity rows"`
}

func (s *Server) artexNode(ctx context.Context, req *mcp.CallToolRequest, in artexNodeIn) (*mcp.CallToolResult, any, error) {
	p, err := s.principal(req)
	if err != nil {
		return fail(err)
	}
	if err := s.require(ctx, p, "artex_node", in.Task, core.GrantReview); err != nil {
		return fail(err)
	}
	if s.deps.DB == nil {
		s.record(ctx, p.ID, "artex_node", in.Task, decAllow, outUnavailable)
		return fail(errors.New("artex_node needs the read-only database; it is not configured. Use artex_graph (API) for node summaries"))
	}
	node, err := s.deps.DB.Node(ctx, in.Task, in.Node)
	if err != nil {
		s.record(ctx, p.ID, "artex_node", in.Task, decAllow, dbOutcome(err))
		return fail(dbError(err, "node"))
	}
	var l lines
	l.add("NODE #%d %s [%s] priority %d origin %s", node.ID, node.Kind, node.State, node.Priority, orDash(node.Origin))
	if node.BlockedReason != "" {
		l.add("blocked: %s", oneLine(node.BlockedReason, 160))
	}
	l.add("payload:\n%s", prettyJSON(node.Payload))
	l.add("%s", nodeEdgesText(ctx, s.deps.DB, in.Task, in.Node))
	if in.IncludeActivity {
		l.add("%s", nodeActivityText(ctx, s.deps.DB, in.Task, in.Node))
	}
	s.record(ctx, p.ID, "artex_node", in.Task, decAllow, outOK)
	return s.text(l.String())
}

// nodeActivityShown is how many of a node's activity rows artex_node lists.
const nodeActivityShown = 40

// nodeEdgesText lists the edges touching node and says how many edges of the
// task were scanned.
func nodeEdgesText(ctx context.Context, r edgeReader, task, node int64) string {
	sc, err := scanNodeEdges(ctx, r, task, node)
	if err != nil {
		return "edges: unavailable (the read-only database read failed)"
	}
	touching := make([]string, 0, len(sc.edges))
	for _, e := range sc.edges {
		touching = append(touching, fmt.Sprintf("%d -%s-> %d", e.SrcID, e.Rel, e.DstID))
	}
	return fmt.Sprintf("edges: %s [%s]", orText(strings.Join(touching, ", "), "none"), sc.coverage())
}

// nodeActivityText lists the node's most recent activity rows and says how
// much of the task's activity was scanned for them.
func nodeActivityText(ctx context.Context, r activityReader, task, node int64) string {
	matched := 0
	sc, err := scanActivity(ctx, r, task, func(a *artexdb.Activity) bool {
		if a.NodeID != node {
			return false
		}
		matched++
		return true
	})
	if err != nil {
		return "activity: unavailable (the read-only database read failed)"
	}
	rows := sc.rows
	if len(rows) > nodeActivityShown {
		rows = rows[len(rows)-nodeActivityShown:]
	}
	var l lines
	l.add("activity: %d row(s) for this node, showing the last %d [%s]", matched, len(rows), sc.coverage())
	for _, a := range rows {
		l.add("  act #%d %s %s%s %s", a.ID, a.Kind, a.Tool, errWord(a.IsError), oneLine(a.Summary, 80))
	}
	return l.String()
}

// --- artex_activity ---------------------------------------------------------

type artexActivityIn struct {
	Task          int64  `json:"task" jsonschema:"the task id"`
	Intent        *int64 `json:"intent,omitempty" jsonschema:"only this intent's activity"`
	Session       string `json:"session,omitempty" jsonschema:"plan | main | main:N | intent:<id>; left out: the whole task"`
	Before        *int64 `json:"before,omitempty" jsonschema:"page back from this activity id"`
	Limit         *int   `json:"limit,omitempty" jsonschema:"rows to return (default 20, max 500)"`
	IncludeDetail bool   `json:"include_detail,omitempty" jsonschema:"include tool input/output, size-capped"`
}

func (s *Server) artexActivity(ctx context.Context, req *mcp.CallToolRequest, in artexActivityIn) (*mcp.CallToolResult, any, error) {
	p, err := s.principal(req)
	if err != nil {
		return fail(err)
	}
	if err := s.require(ctx, p, "artex_activity", in.Task, core.GrantReview); err != nil {
		return fail(err)
	}
	hq := artexapi.HistoryQuery{Session: in.Session, Before: derefInt64(in.Before), Limit: limitOr(in.Limit, 20, 500)}
	if in.Intent != nil && *in.Intent > 0 {
		hq.Session = fmt.Sprintf("intent:%d", *in.Intent)
	}
	hist, whole, note, err := s.activityPage(ctx, in.Task, hq)
	if err != nil {
		s.record(ctx, p.ID, "artex_activity", in.Task, decAllow, outcomeFor(err))
		return fail(apiError(err))
	}
	items := hist.Items
	rows := make([]string, len(items))
	for i, a := range items {
		who := ""
		if whole {
			who = feedWho(a)
		}
		rows[i] = fmt.Sprintf("  #%d %s%s %s%s %s", a.Seq, who, a.Kind, a.Tool, errWord(a.IsError), oneLine(a.Summary, 100))
		if in.IncludeDetail && len(items) <= 20 {
			if d, derr := s.deps.API.ActivityDetail(ctx, in.Task, a.Seq); derr != nil {
				rows[i] += "\n      " + unavailable("detail", derr)
			} else if d != "" {
				rows[i] += "\n      detail: " + oneLine(d, 400)
			}
		}
	}
	s.record(ctx, p.ID, "artex_activity", in.Task, decAllow, outOK)
	// The page is oldest first and pages back: rows that do not fit are held
	// back from its start, and before= continues from the oldest row shown.
	return s.text(note + fitRows(s.viewCap()-len(note), len(rows), func(n int) string {
		held := len(rows) - n
		before := hist.EarliestCursor
		if held > 0 {
			before = items[len(items)-1].Seq + 1
			if n > 0 {
				before = items[held].Seq
			}
		}
		var l lines
		l.add("%d activity row(s)%s:", n, moreWord(hist.HasMore || held > 0))
		switch {
		case n == 0 && held > 0:
			l.add("(no row of this page fits the view limit: call again with a smaller limit or without include_detail)")
		case held > 0:
			l.add("(the %d older row(s) of this page did not fit the view limit: page back for them)", held)
		}
		for _, r := range rows[held:] {
			l.add("%s", r)
		}
		if hist.HasMore || held > 0 {
			l.add("more: pass before=%d to page back", before)
		}
		return l.String()
	}))
}

// activityPage reads one page of a session's activity, or of the whole task's
// when no session is named (whole). ARTEX's API lists one session at a time, the
// main agent's by default; the whole feed comes from the database, and note says
// what is shown when that cannot be read.
func (s *Server) activityPage(ctx context.Context, task int64, hq artexapi.HistoryQuery) (hist *artexapi.ActivityHistory, whole bool, note string, err error) {
	if hq.Session == "" {
		if s.deps.DB != nil {
			if hist, err = taskFeed(ctx, s.deps.DB, task, hq.Before, hq.Limit); err == nil {
				return hist, true, "", nil
			}
			s.log.Warn("task activity not read from the database", "task", task, "err", err)
		}
		note = "(the main agent's session only: the read-only database is needed for the whole task's feed; use session=plan or intent=<id> for the others)\n"
	}
	hist, err = s.deps.API.ActivityHistory(ctx, task, hq)
	return hist, false, note, err
}

// feedReader is the part of *artexdb.DB the whole-task feed uses.
type feedReader interface {
	ActivityBefore(ctx context.Context, taskID, before int64, limit int) ([]artexdb.Activity, error)
}

// taskFeed reads one page of a task's activity over all its sessions, oldest
// first like ARTEX's own pages.
func taskFeed(ctx context.Context, db feedReader, task, before int64, limit int) (*artexapi.ActivityHistory, error) {
	acts, err := db.ActivityBefore(ctx, task, before, limit+1) // one more tells whether older rows exist
	if err != nil {
		return nil, err
	}
	page := &artexapi.ActivityHistory{EarliestCursor: before, HasMore: len(acts) > limit}
	for _, a := range slices.Backward(acts[:min(len(acts), limit)]) {
		page.Items = append(page.Items, artexapi.Activity{Seq: a.ID, IntentID: artexapi.ID(a.NodeID), Worker: a.Worker,
			Kind: a.Kind, Tool: a.Tool, IsError: a.IsError, Summary: a.Summary, MainSeg: a.MainSeg})
	}
	if len(page.Items) > 0 {
		page.EarliestCursor = page.Items[0].Seq
	}
	return page, nil
}

// feedWho names the session of a row in the whole task's feed.
func feedWho(a artexapi.Activity) string {
	who := orDash(oneLine(a.Worker, 40))
	if a.IntentID > 0 {
		who += fmt.Sprintf(" intent %s", a.IntentID)
	}
	return "[" + who + "] "
}

// --- artex_findings ---------------------------------------------------------

type artexFindingsIn struct {
	Task    *int64 `json:"task,omitempty" jsonschema:"the task id (required to list, or to report)"`
	Finding *int64 `json:"finding,omitempty" jsonschema:"a finding id to fetch in detail"`
	Status  string `json:"status,omitempty" jsonschema:"filter the list by finding status"`
	Report  bool   `json:"report,omitempty" jsonschema:"return the task's report (Markdown) instead of a list"`
}

func (s *Server) artexFindings(ctx context.Context, req *mcp.CallToolRequest, in artexFindingsIn) (*mcp.CallToolResult, any, error) {
	p, err := s.principal(req)
	if err != nil {
		return fail(err)
	}
	// Report path.
	if in.Report {
		if in.Task == nil {
			return fail(errors.New("report=true needs a task"))
		}
		if err := s.require(ctx, p, "artex_findings", *in.Task, core.GrantReview); err != nil {
			return fail(err)
		}
		rep, err := s.deps.API.Report(ctx, *in.Task)
		if err != nil {
			s.record(ctx, p.ID, "artex_findings", *in.Task, decAllow, outcomeFor(err))
			return fail(apiError(err))
		}
		s.record(ctx, p.ID, "artex_findings", *in.Task, decAllow, outOK)
		return s.text(rep)
	}
	// Single finding.
	if in.Finding != nil && *in.Finding > 0 {
		task, err := s.resolveFindingTask(ctx, p, core.GrantReview, *in.Finding, taskHint(in.Task))
		if err != nil {
			s.record(ctx, p.ID, "artex_findings", taskHint(in.Task), decDeny, outDenied)
			return fail(err)
		}
		f, err := s.deps.API.Finding(ctx, task, *in.Finding)
		if err != nil {
			s.record(ctx, p.ID, "artex_findings", task, decAllow, outcomeFor(err))
			return fail(apiError(err))
		}
		s.record(ctx, p.ID, "artex_findings", task, decAllow, outOK)
		var l lines
		l.add("FINDING #%s %q [%s/%s]", f.ID, f.Name, f.Severity, f.Status)
		l.add("vulnclass %s · verification %s · PoE %d · traffic %d", orDash(f.VulnClass), orText(f.VerificationStatus, "unverified"), f.PoELevel, f.TrafficCount)
		if f.Summary != "" {
			l.add("summary: %s", oneLine(f.Summary, 300))
		}
		if f.Report != "" {
			l.add("report:\n%s", f.Report)
		}
		return s.text(l.String())
	}
	// List.
	if in.Task == nil {
		return fail(errors.New("provide task (to list) or finding (to fetch one)"))
	}
	if err := s.require(ctx, p, "artex_findings", *in.Task, core.GrantReview); err != nil {
		return fail(err)
	}
	fs, err := s.deps.API.TaskFindings(ctx, *in.Task)
	if err != nil {
		s.record(ctx, p.ID, "artex_findings", *in.Task, decAllow, outcomeFor(err))
		return fail(apiError(err))
	}
	s.record(ctx, p.ID, "artex_findings", *in.Task, decAllow, outOK)
	var l lines
	n := 0
	for _, f := range fs {
		if in.Status != "" && f.Status != in.Status {
			continue
		}
		n++
		l.add("  #%s [%s/%s] %s · %s · traffic %d", f.ID, f.Severity, f.Status, oneLine(f.Name, 70), orText(f.VerificationStatus, "unverified"), f.TrafficCount)
	}
	return s.textf("%d finding(s):\n%s", n, l.String())
}

// --- artex_traffic ----------------------------------------------------------

type artexTrafficIn struct {
	Task     int64  `json:"task" jsonschema:"the task id"`
	Host     string `json:"host,omitempty"`
	Method   string `json:"method,omitempty"`
	Path     string `json:"path,omitempty"`
	Status   string `json:"status,omitempty" jsonschema:"HTTP status or class like 2xx"`
	Q        string `json:"q,omitempty" jsonschema:"free-text search"`
	Exchange string `json:"exchange,omitempty" jsonschema:"an exchange id to fetch in full"`
	Part     string `json:"part,omitempty" jsonschema:"when fetching an exchange: request or response"`
}

func (s *Server) artexTraffic(ctx context.Context, req *mcp.CallToolRequest, in artexTrafficIn) (*mcp.CallToolResult, any, error) {
	p, err := s.principal(req)
	if err != nil {
		return fail(err)
	}
	if err := s.require(ctx, p, "artex_traffic", in.Task, core.GrantReview); err != nil {
		return fail(err)
	}
	if in.Exchange != "" {
		raw, err := s.deps.API.TrafficExchange(ctx, in.Task, in.Exchange)
		if err != nil {
			if errors.Is(err, artexapi.ErrExchangeNotInTask) {
				s.record(ctx, p.ID, "artex_traffic", in.Task, decDeny, outDenied)
				return fail(errors.New("that exchange was not captured for this task"))
			}
			s.record(ctx, p.ID, "artex_traffic", in.Task, decAllow, outcomeFor(err))
			return fail(apiError(err))
		}
		s.record(ctx, p.ID, "artex_traffic", in.Task, decAllow, outOK)
		if in.Part == "request" || in.Part == "response" {
			if part := extractJSONField(raw, exchangePartKey(in.Part)); part != "" {
				return s.text(part)
			}
		}
		return s.text(prettyJSON(raw))
	}
	page, err := s.deps.API.Traffic(ctx, in.Task, artexapi.TrafficQuery{Host: in.Host, Method: in.Method, Path: in.Path, Status: in.Status, Text: in.Q})
	if err != nil {
		s.record(ctx, p.ID, "artex_traffic", in.Task, decAllow, outcomeFor(err))
		return fail(apiError(err))
	}
	s.record(ctx, p.ID, "artex_traffic", in.Task, decAllow, outOK)
	// Enabled is ARTEX's capture switch now; the exchanges recorded earlier are
	// listed either way.
	note := ""
	if !page.Enabled {
		note = "ARTEX's traffic capture is off now: new requests are not recorded\n"
	}
	rows := make([]string, len(page.Exchanges))
	for i, e := range page.Exchanges {
		rows[i] = fmt.Sprintf("  %s · %s %s · %d · %s · %dB", e.ID, e.Method, oneLine(e.URL, 80), e.Status, e.Host, e.RespLen)
	}
	return s.text(note + fitList(s.viewCap()-len(note), rows, page.Total, "exchange(s); fetch one with exchange=<id>:",
		"exchange(s) not shown: narrow with host, method, path, status or q"))
}

// --- artex_sql (gated off) --------------------------------------------------

type artexSQLIn struct {
	Query string `json:"query" jsonschema:"a read-only SQL query over the brain_ro views"`
}

func (s *Server) artexSQL(ctx context.Context, req *mcp.CallToolRequest, in artexSQLIn) (*mcp.CallToolResult, any, error) {
	p, err := s.principal(req)
	if err != nil {
		return fail(err)
	}
	// The shared read-only role spans every task, so arbitrary SQL cannot
	// enforce the caller's per-task grants (plan §6.9). It stays unavailable
	// until database-level task isolation and negative tests prove equivalence.
	s.record(ctx, p.ID, "artex_sql", 0, decDeny, outUnavailable)
	return fail(errors.New("artex_sql is disabled: the shared read-only role cannot enforce per-task isolation. Use artex_graph, artex_node and artex_activity, which filter by task"))
}

// --- artex_transcript (unavailable until an approved source exists) ---------

type artexTranscriptIn struct {
	Session string `json:"session,omitempty" jsonschema:"a Norma session id"`
	Task    *int64 `json:"task,omitempty" jsonschema:"the task id (with role)"`
	Role    string `json:"role,omitempty" jsonschema:"goals|planner|worker|mainagent"`
	Intent  *int64 `json:"intent,omitempty" jsonschema:"worker intent id"`
	From    *int   `json:"from,omitempty" jsonschema:"start offset"`
}

func (s *Server) artexTranscript(ctx context.Context, req *mcp.CallToolRequest, in artexTranscriptIn) (*mcp.CallToolResult, any, error) {
	p, err := s.principal(req)
	if err != nil {
		return fail(err)
	}
	// Resolve and authorize the task even though no page is returned: the grant
	// check is part of the contract, and transcript access is never automatic.
	task := taskHint(in.Task)
	if task == 0 && in.Session != "" {
		task = s.taskOfSession(ctx, in.Session)
	}
	if task > 0 && !s.deps.Access.Has(p.ID, task, core.GrantTranscript) {
		s.record(ctx, p.ID, "artex_transcript", task, decDeny, outDenied)
		return fail(grantError(core.GrantTranscript, task))
	}
	// ARTEX keeps transcripts owner-only (plan §6.9); there is no approved
	// read-only source today, so the tool reports unavailable rather than
	// widening ARTEX's directory permissions. Review uses artex_activity.
	s.record(ctx, p.ID, "artex_transcript", task, decAllow, outUnavailable)
	return s.text("unavailable: no approved read-only transcript source is configured. ARTEX keeps transcripts owner-only; use artex_activity (with include_detail) for what a role saw and did")
}

// --- shared helpers ---------------------------------------------------------

// resolveFindingTask establishes a finding's task server-side: it trusts a hint
// only after ARTEX confirms the finding belongs to it, otherwise it searches
// the principal's granted tasks (plan §6.12: deny when ownership is unknown).
func (s *Server) resolveFindingTask(ctx context.Context, p core.Principal, g core.Grant, findingID, hint int64) (int64, error) {
	if hint > 0 {
		if !s.deps.Access.Has(p.ID, hint, g) {
			return 0, grantError(g, hint)
		}
		if _, err := s.deps.API.Finding(ctx, hint, findingID); err != nil {
			return 0, errf("finding #%d is not part of task %d (or you cannot see it)", findingID, hint)
		}
		return hint, nil
	}
	all, ids := s.deps.Access.Tasks(p.ID, g)
	if all {
		return 0, errf("specify task: you hold a wildcard grant, so the finding's task must be named")
	}
	for _, t := range ids {
		if _, err := s.deps.API.Finding(ctx, t, findingID); err == nil {
			return t, nil
		}
	}
	return 0, errf("finding #%d is not part of any task you may see; pass task=<id> if you know it", findingID)
}

func taskHint(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

func sectionSet(want, def []string) map[string]bool {
	src := def
	if len(want) > 0 {
		src = want
	}
	m := map[string]bool{}
	for _, s := range src {
		m[strings.ToLower(s)] = true
	}
	return m
}

func limitOr(p *int, def, max int) int {
	if p == nil || *p <= 0 {
		return def
	}
	if *p > max {
		return max
	}
	return *p
}

func derefInt64(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

func sevSummary(c artexapi.SeverityCounts) string {
	return fmt.Sprintf("C%d H%d M%d L%d", c.Critical, c.High, c.Medium, c.Low)
}

func turboWord(t bool) string {
	if t {
		return "turbo"
	}
	return "standard"
}

func pausedWord(paused, queued bool) string {
	switch {
	case paused:
		return " (paused)"
	case queued:
		return " (queued)"
	default:
		return ""
	}
}

func reasonSuffix(r string) string {
	if strings.TrimSpace(r) == "" {
		return ""
	}
	return " — " + oneLine(r, 160)
}

func errWord(isErr bool) string {
	if isErr {
		return " ERROR"
	}
	return ""
}

func moreWord(more bool) string {
	if more {
		return " (more available)"
	}
	return ""
}

func kvcounts(m map[string]int) string {
	if len(m) == 0 {
		return "none"
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s:%d", k, m[k]))
	}
	return strings.Join(parts, " ")
}

func payloadGist(payload string) string {
	for _, key := range []string{"summary", "text", "name", "title"} {
		if v := extractJSONField([]byte(payload), key); v != "" {
			return v
		}
	}
	return oneLine(payload, 90)
}

func exchangePartKey(part string) string {
	if part == "request" {
		return "req"
	}
	return "resp"
}
