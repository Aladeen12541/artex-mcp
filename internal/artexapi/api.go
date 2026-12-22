package artexapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"artex-mcp/internal/core"
)

// Client is the runtime ARTEX client. It implements core.TaskResolver from
// GET /api/tasks for deployments without the read-only database.
type Client struct {
	c *conn

	refreshMu   sync.Mutex // one task-list refresh at a time
	cacheMu     sync.RWMutex
	expToTask   map[int64]int64
	lastRefresh time.Time

	profilesMu sync.Mutex // guards profiles; one profile-list fetch at a time
	profiles   *profileModelsCache
}

var _ core.TaskResolver = (*Client)(nil)

// New returns a runtime client. It logs in lazily, on the first call.
func New(o Options) (*Client, error) {
	c, err := newConn(o, runtimeRoutes)
	if err != nil {
		return nil, err
	}
	return &Client{c: c, expToTask: map[int64]int64{}}, nil
}

// Close logs the session out; later calls fail with ErrClosed.
func (cl *Client) Close(ctx context.Context) { cl.c.close(ctx) }

// Do performs an allowlisted call. path is a concrete path such as
// /api/tasks/12; query values are validated per route; body, if not nil, is
// sent as JSON. Prefer the typed helpers: they also check that id-addressed
// findings and exchanges belong to the task named by the caller.
func (cl *Client) Do(ctx context.Context, method, path string, query url.Values, body any) (*Response, error) {
	return cl.c.do(ctx, method, path, query, body)
}

// call performs a call and decodes a JSON answer into out (if not nil).
func (cl *Client) call(ctx context.Context, method, path string, query url.Values, body, out any) error {
	resp, err := cl.c.do(ctx, method, path, query, body)
	if err != nil {
		return err
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(resp.Body, out); err != nil {
		return fmt.Errorf("artexapi: decode %s %s: %w", method, patternOf(cl.c.routes, method, path), err)
	}
	return nil
}

func patternOf(routes []route, method, path string) string {
	if r := match(routes, method, path); r != nil {
		return r.pattern
	}
	return "?"
}

func taskQuery(taskID int64) url.Values {
	return url.Values{"task": {strconv.FormatInt(taskID, 10)}}
}

func i64(v int64) string { return strconv.FormatInt(v, 10) }

// ---- Tasks -----------------------------------------------------------------

// ListTasks returns ARTEX's task list (deleted and archived tasks excluded).
// companyID 0 lists every task.
func (cl *Client) ListTasks(ctx context.Context, companyID int64) (*TaskList, error) {
	var q url.Values
	if companyID > 0 {
		q = url.Values{"company": {i64(companyID)}}
	}
	var out TaskList
	if err := cl.call(ctx, "GET", "/api/tasks", q, nil, &out); err != nil {
		return nil, err
	}
	cl.remember(out.Tasks...)
	return &out, nil
}

// GetTask returns one task with its planner state.
func (cl *Client) GetTask(ctx context.Context, taskID int64) (*Task, error) {
	var out Task
	if err := cl.call(ctx, "GET", "/api/tasks/"+i64(taskID), nil, nil, &out); err != nil {
		return nil, err
	}
	cl.remember(out)
	return &out, nil
}

// CreateTask creates a task. Turbo is always sent explicitly.
func (cl *Client) CreateTask(ctx context.Context, r CreateTaskRequest) (*Task, error) {
	if strings.TrimSpace(r.Description) == "" && strings.TrimSpace(r.Goal) == "" {
		return nil, fmt.Errorf("artexapi: a task needs a goal or a description")
	}
	if r.TimeoutSeconds < 0 {
		return nil, fmt.Errorf("artexapi: timeout_seconds must not be negative")
	}
	if r.TaskMode != "" && r.TaskMode != "goal" && r.TaskMode != "coverage" {
		return nil, fmt.Errorf("artexapi: task_mode must be goal or coverage")
	}
	var out Task
	if err := cl.call(ctx, "POST", "/api/tasks", nil, r, &out); err != nil {
		return nil, err
	}
	cl.remember(out)
	return &out, nil
}

// TaskOutcome returns GET /api/tasks/{id}/outcome as raw JSON.
func (cl *Client) TaskOutcome(ctx context.Context, taskID int64) (json.RawMessage, error) {
	return cl.raw(ctx, "/api/tasks/"+i64(taskID)+"/outcome", nil)
}

// TaskCoverage returns GET /api/tasks/{id}/coverage as raw JSON.
func (cl *Client) TaskCoverage(ctx context.Context, taskID int64) (json.RawMessage, error) {
	return cl.raw(ctx, "/api/tasks/"+i64(taskID)+"/coverage", nil)
}

// TaskLLMResolution returns the per-role resolved LLM of a task as raw JSON.
func (cl *Client) TaskLLMResolution(ctx context.Context, taskID int64) (json.RawMessage, error) {
	return cl.raw(ctx, "/api/tasks/"+i64(taskID)+"/llm/resolution", nil)
}

// Stats returns GET /api/stats?task= as raw JSON.
func (cl *Client) Stats(ctx context.Context, taskID int64) (json.RawMessage, error) {
	return cl.raw(ctx, "/api/stats", taskQuery(taskID))
}

func (cl *Client) raw(ctx context.Context, path string, q url.Values) (json.RawMessage, error) {
	resp, err := cl.c.do(ctx, "GET", path, q, nil)
	if err != nil {
		return nil, err
	}
	if !json.Valid(resp.Body) {
		return nil, fmt.Errorf("artexapi: GET %s: answer is not JSON", patternOf(cl.c.routes, "GET", path))
	}
	return json.RawMessage(resp.Body), nil
}

// TaskGoals lists a task's goals.
func (cl *Client) TaskGoals(ctx context.Context, taskID int64) ([]Goal, error) {
	var out struct {
		Goals []Goal `json:"goals"`
	}
	if err := cl.call(ctx, "GET", "/api/tasks/"+i64(taskID)+"/goals", nil, nil, &out); err != nil {
		return nil, err
	}
	return out.Goals, nil
}

// Task control actions.
const (
	TaskPause          = "pause"
	TaskResume         = "resume"
	TaskResumePlanning = "resume_planning"
)

// ControlTask pauses or resumes a task, or resumes its planning.
func (cl *Client) ControlTask(ctx context.Context, taskID int64, action string) (*ControlResult, error) {
	if action != TaskPause && action != TaskResume && action != TaskResumePlanning {
		return nil, fmt.Errorf("artexapi: task action must be pause, resume or resume_planning")
	}
	var out ControlResult
	err := cl.call(ctx, "POST", "/api/tasks/"+i64(taskID)+"/control", nil, map[string]string{"action": action}, &out)
	return &out, err
}

// ExtendTask adds 1..3600 seconds to a task's time budget.
func (cl *Client) ExtendTask(ctx context.Context, taskID int64, seconds int) (*ExtendResult, error) {
	if seconds < 1 || seconds > 3600 {
		return nil, fmt.Errorf("artexapi: seconds must be 1..3600")
	}
	var out ExtendResult
	err := cl.call(ctx, "POST", "/api/tasks/"+i64(taskID)+"/extend", nil, map[string]int{"seconds": seconds}, &out)
	return &out, err
}

// AddGoal adds a goal to a task.
func (cl *Client) AddGoal(ctx context.Context, taskID int64, text, vulnClass string) (*Goal, error) {
	if strings.TrimSpace(text) == "" {
		return nil, fmt.Errorf("artexapi: goal text is required")
	}
	var out Goal
	err := cl.call(ctx, "POST", "/api/tasks/"+i64(taskID)+"/goals", nil, map[string]string{"text": text, "vulnclass": vulnClass}, &out)
	return &out, err
}

// EditGoal changes a goal's text and vulnerability class.
func (cl *Client) EditGoal(ctx context.Context, taskID, goalID int64, text, vulnClass string) (*Goal, error) {
	if strings.TrimSpace(text) == "" {
		return nil, fmt.Errorf("artexapi: goal text is required")
	}
	var out Goal
	err := cl.call(ctx, "PATCH", "/api/tasks/"+i64(taskID)+"/goals/"+i64(goalID), nil, map[string]string{"text": text, "vulnclass": vulnClass}, &out)
	return &out, err
}

// WaiveGoal marks a goal abandoned with the operator's reason.
func (cl *Client) WaiveGoal(ctx context.Context, taskID, goalID int64, reason string) (*Goal, error) {
	if strings.TrimSpace(reason) == "" {
		return nil, fmt.Errorf("artexapi: a waiver needs a reason")
	}
	var out Goal
	err := cl.call(ctx, "PATCH", "/api/tasks/"+i64(taskID)+"/goals/"+i64(goalID), nil, map[string]string{"state": "abandoned", "reason": reason}, &out)
	return &out, err
}

// DeleteGoal deletes a goal.
func (cl *Client) DeleteGoal(ctx context.Context, taskID, goalID int64) error {
	return cl.call(ctx, "DELETE", "/api/tasks/"+i64(taskID)+"/goals/"+i64(goalID), nil, nil, nil)
}

// Intent control actions and modes.
const (
	IntentPause    = "pause"
	IntentResume   = "resume"
	IntentCancel   = "cancel"
	IntentSoftStop = "soft"
	IntentHardStop = "hard"
)

// ControlIntent pauses, resumes or cancels an intent. A cancel needs a
// reason; mode is "", soft or hard.
func (cl *Client) ControlIntent(ctx context.Context, taskID, intentID int64, action, reason, mode string) (*IntentControlResult, error) {
	switch {
	case action != IntentPause && action != IntentResume && action != IntentCancel:
		return nil, fmt.Errorf("artexapi: intent action must be pause, resume or cancel")
	case action == IntentCancel && strings.TrimSpace(reason) == "":
		return nil, fmt.Errorf("artexapi: cancelling an intent needs a reason")
	case mode != "" && mode != IntentSoftStop && mode != IntentHardStop:
		return nil, fmt.Errorf("artexapi: mode must be soft or hard")
	}
	body := map[string]string{"action": action}
	if reason != "" {
		body["reason"] = reason
	}
	if mode != "" {
		body["mode"] = mode
	}
	var out IntentControlResult
	err := cl.call(ctx, "POST", "/api/tasks/"+i64(taskID)+"/intents/"+i64(intentID)+"/control", nil, body, &out)
	return &out, err
}

var requestIDRE = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)

// MessageIntent sends a message (at most 4000 characters) to a paused intent
// of a running task. requestID (1-128 letters, digits, '-', '_', '.', ':')
// makes the call idempotent.
func (cl *Client) MessageIntent(ctx context.Context, taskID, intentID int64, message, requestID string) (*IntentMessageResult, error) {
	switch {
	case strings.TrimSpace(message) == "":
		return nil, fmt.Errorf("artexapi: message is required")
	case utf8.RuneCountInString(message) > 4000:
		return nil, fmt.Errorf("artexapi: message is longer than 4000 characters")
	case !requestIDRE.MatchString(requestID):
		return nil, fmt.Errorf("artexapi: request_id must be 1-128 letters, digits, '-', '_', '.' or ':'")
	}
	var out IntentMessageResult
	err := cl.call(ctx, "POST", "/api/tasks/"+i64(taskID)+"/intents/"+i64(intentID)+"/messages", nil,
		map[string]string{"message": message, "request_id": requestID}, &out)
	return &out, err
}

// RerunIntent reopens a blocked, exhausted or stopped intent.
func (cl *Client) RerunIntent(ctx context.Context, taskID, intentID int64) (*RerunResult, error) {
	var out RerunResult
	err := cl.call(ctx, "POST", "/api/tasks/"+i64(taskID)+"/intents/"+i64(intentID)+"/rerun", nil, nil, &out)
	return &out, err
}

// RerunBlocked reopens every blocked intent of a task.
func (cl *Client) RerunBlocked(ctx context.Context, taskID int64) (*RerunResult, error) {
	var out RerunResult
	err := cl.call(ctx, "POST", "/api/tasks/"+i64(taskID)+"/intents/rerun-blocked", nil, nil, &out)
	return &out, err
}

// ---- Main-agent chat --------------------------------------------------------

// Chat sends a message to a task's main agent. ARTEX answers 409 while the
// main agent is busy.
func (cl *Client) Chat(ctx context.Context, taskID int64, message string) (*ChatResult, error) {
	if strings.TrimSpace(message) == "" {
		return nil, fmt.Errorf("artexapi: message is required")
	}
	var out ChatResult
	err := cl.call(ctx, "POST", "/api/chat", taskQuery(taskID), map[string]string{"message": message}, &out)
	return &out, err
}

// StopChat stops the main agent's current reply; it returns the status
// (idle or stopping).
func (cl *Client) StopChat(ctx context.Context, taskID int64) (string, error) {
	var out struct {
		Status string `json:"status"`
	}
	err := cl.call(ctx, "POST", "/api/tasks/"+i64(taskID)+"/chat/stop", nil, nil, &out)
	return out.Status, err
}

// ChatRunning reports whether the main agent is replying.
func (cl *Client) ChatRunning(ctx context.Context, taskID int64) (bool, error) {
	var out struct {
		Running bool `json:"running"`
	}
	err := cl.call(ctx, "GET", "/api/tasks/"+i64(taskID)+"/chat/status", nil, nil, &out)
	return out.Running, err
}

// ---- Exploration --------------------------------------------------------------

// HistoryQuery selects a page of a session's activity.
type HistoryQuery struct {
	Session string // main (current segment), main:<N>, plan, intent:<id>; "" = main
	Before  int64  // activity id to page back from; 0 = newest
	Limit   int    // 1..500; 0 = ARTEX default
}

// ActivityHistory returns one page of a session's activity, oldest first.
func (cl *Client) ActivityHistory(ctx context.Context, taskID int64, hq HistoryQuery) (*ActivityHistory, error) {
	q := taskQuery(taskID)
	if hq.Session != "" {
		q.Set("session", hq.Session)
	}
	if hq.Before > 0 {
		q.Set("before", i64(hq.Before))
	}
	if hq.Limit != 0 {
		if hq.Limit < 1 || hq.Limit > 500 {
			return nil, fmt.Errorf("artexapi: limit must be 1..500")
		}
		q.Set("limit", strconv.Itoa(hq.Limit))
	}
	var out ActivityHistory
	if err := cl.call(ctx, "GET", "/api/exploration/activity/history", q, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Activity returns activity after the id since (details omitted), optionally
// for one intent. limit 0 = ARTEX default.
func (cl *Client) Activity(ctx context.Context, taskID, since int64, limit int, intentID int64) (*ActivityPage, error) {
	q := taskQuery(taskID)
	if since > 0 {
		q.Set("since", i64(since))
	}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	if intentID > 0 {
		q.Set("intent", i64(intentID))
	}
	var out ActivityPage
	if err := cl.call(ctx, "GET", "/api/exploration/activity", q, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ActivityDetail returns the full tool input/output of one activity row.
func (cl *Client) ActivityDetail(ctx context.Context, taskID, seq int64) (string, error) {
	var out struct {
		Detail string `json:"detail"`
	}
	err := cl.call(ctx, "GET", "/api/exploration/activity/"+i64(seq), taskQuery(taskID), nil, &out)
	return out.Detail, err
}

// NodeQuery filters GET /api/exploration/nodes.
type NodeQuery struct {
	Kinds  []string // goal, intent, fact, finding, hint, digest, begin
	States []string
	Text   string // ARTEX's q search
	Asc    bool
	Page   int // 1-based; 0 = first
	Size   int // 0 = ARTEX default
}

// Nodes returns one page of a task's graph nodes.
func (cl *Client) Nodes(ctx context.Context, taskID int64, nq NodeQuery) (*NodePage, error) {
	q := taskQuery(taskID)
	if len(nq.Kinds) > 0 {
		q.Set("kind", strings.Join(nq.Kinds, ","))
	}
	if len(nq.States) > 0 {
		q.Set("state", strings.Join(nq.States, ","))
	}
	if nq.Text != "" {
		q.Set("q", nq.Text)
	}
	if nq.Asc {
		q.Set("order", "asc")
	}
	if nq.Page > 0 {
		q.Set("page", strconv.Itoa(nq.Page))
	}
	if nq.Size > 0 {
		q.Set("size", strconv.Itoa(nq.Size))
	}
	var out NodePage
	if err := cl.call(ctx, "GET", "/api/exploration/nodes", q, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Graph returns a task's whole graph.
func (cl *Client) Graph(ctx context.Context, taskID int64) (*Graph, error) {
	var out Graph
	if err := cl.call(ctx, "GET", "/api/exploration/graph", taskQuery(taskID), nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ---- Findings -----------------------------------------------------------------

// ErrFindingNotInTask is returned when a finding id does not belong to the
// task named by the caller (or, for changes, belongs to it only by inheritance).
var ErrFindingNotInTask = errors.New("artexapi: finding is not part of this task")

// TaskFindings lists a task's findings.
func (cl *Client) TaskFindings(ctx context.Context, taskID int64) ([]Finding, error) {
	var out []Finding
	if err := cl.call(ctx, "GET", "/api/exploration/findings", taskQuery(taskID), nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func contextTask(taskID int64) url.Values {
	return url.Values{"context_task": {i64(taskID)}}
}

// Finding returns a finding (findings-table id) in the context of a task:
// ARTEX answers 404 unless the finding belongs to the task or is inherited
// by it from a source task.
func (cl *Client) Finding(ctx context.Context, taskID, findingID int64) (*Finding, error) {
	var out Finding
	if err := cl.call(ctx, "GET", "/api/exploration/findings/"+i64(findingID), contextTask(taskID), nil, &out); err != nil {
		if StatusOf(err) == 404 {
			return nil, fmt.Errorf("%w: %w", ErrFindingNotInTask, err)
		}
		return nil, err
	}
	return &out, nil
}

// FindingTraffic returns a finding's bound traffic (ARTEX checks the task
// context) as raw JSON.
func (cl *Client) FindingTraffic(ctx context.Context, taskID, findingID int64) (json.RawMessage, error) {
	return cl.raw(ctx, "/api/exploration/findings/"+i64(findingID)+"/traffic", contextTask(taskID))
}

// FindingRetests lists a finding's retests after checking that the finding
// is visible in the task.
func (cl *Client) FindingRetests(ctx context.Context, taskID, findingID int64) (json.RawMessage, error) {
	if _, err := cl.Finding(ctx, taskID, findingID); err != nil {
		return nil, err
	}
	return cl.raw(ctx, "/api/exploration/findings/"+i64(findingID)+"/retests", nil)
}

// ownFinding checks that the finding originates in the task: ARTEX applies
// changes to a finding's origin task, so an inherited finding is refused.
func (cl *Client) ownFinding(ctx context.Context, taskID, findingID int64) error {
	f, err := cl.Finding(ctx, taskID, findingID)
	if err != nil {
		return err
	}
	if int64(f.TaskID) != taskID || f.Inherited {
		return ErrFindingNotInTask
	}
	return nil
}

// DeepenFinding queues a deep-exploitation intent for a finding of the task.
func (cl *Client) DeepenFinding(ctx context.Context, taskID, findingID int64, description string) (*DeepenResult, error) {
	if strings.TrimSpace(description) == "" {
		return nil, fmt.Errorf("artexapi: description is required")
	}
	if err := cl.ownFinding(ctx, taskID, findingID); err != nil {
		return nil, err
	}
	var out DeepenResult
	err := cl.call(ctx, "POST", "/api/exploration/findings/"+i64(findingID)+"/deepen", nil, map[string]string{"description": description}, &out)
	return &out, err
}

// RetestFinding starts a retest of a finding of the task.
func (cl *Client) RetestFinding(ctx context.Context, taskID, findingID int64, notes string) (*RetestResult, error) {
	if err := cl.ownFinding(ctx, taskID, findingID); err != nil {
		return nil, err
	}
	var out RetestResult
	err := cl.call(ctx, "POST", "/api/exploration/findings/"+i64(findingID)+"/retests", nil, map[string]string{"notes": notes}, &out)
	return &out, err
}

// Finding status and report-state values ARTEX accepts.
var (
	FindingStatuses     = []string{"pending", "in_progress", "confirmed", "resolved", "fixed", "false_positive", "ignored", "duplicate", "risk_accepted"}
	FindingReportStates = []string{"none", "submitted", "accepted", "rejected", "duplicate"}
	FindingSeverities   = []string{"critical", "high", "medium", "low"}
)

// PatchFinding changes a finding of the task.
func (cl *Client) PatchFinding(ctx context.Context, taskID, findingID int64, p FindingPatch) (*Finding, error) {
	switch {
	case p.Status == nil && p.ReportState == nil && p.Severity == nil && p.Name == nil && p.VulnClass == nil:
		return nil, fmt.Errorf("artexapi: nothing to change")
	case p.Status != nil && !slices.Contains(FindingStatuses, *p.Status):
		return nil, fmt.Errorf("artexapi: unknown finding status")
	case p.ReportState != nil && !slices.Contains(FindingReportStates, *p.ReportState):
		return nil, fmt.Errorf("artexapi: unknown report state")
	case p.Severity != nil && !slices.Contains(FindingSeverities, *p.Severity):
		return nil, fmt.Errorf("artexapi: unknown severity")
	}
	if err := cl.ownFinding(ctx, taskID, findingID); err != nil {
		return nil, err
	}
	var out Finding
	if err := cl.call(ctx, "PATCH", "/api/exploration/findings/"+i64(findingID), nil, p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ---- Report, traffic, approvals ---------------------------------------------

// Report returns a task's report (Markdown).
func (cl *Client) Report(ctx context.Context, taskID int64) (string, error) {
	resp, err := cl.c.do(ctx, "GET", "/api/report", taskQuery(taskID), nil)
	if err != nil {
		return "", err
	}
	return string(resp.Body), nil
}

// TrafficQuery filters a task's captured traffic.
type TrafficQuery struct {
	Host, Method, Path, Status, Text string
	Page                             int // 0-based
	Size                             int // 0 = ARTEX default (100), at most 500
}

// Traffic lists exchanges captured for a task.
func (cl *Client) Traffic(ctx context.Context, taskID int64, tq TrafficQuery) (*TrafficPage, error) {
	q := url.Values{"task_id": {i64(taskID)}}
	for k, v := range map[string]string{"host": tq.Host, "method": tq.Method, "path": tq.Path, "status": tq.Status, "q": tq.Text} {
		if v != "" {
			q.Set(k, v)
		}
	}
	if tq.Page > 0 {
		q.Set("page", strconv.Itoa(tq.Page))
	}
	if tq.Size > 0 {
		q.Set("size", strconv.Itoa(tq.Size))
	}
	var out TrafficPage
	if err := cl.call(ctx, "GET", "/api/traffic", q, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ErrExchangeNotInTask is returned when an exchange was not captured for the task.
var ErrExchangeNotInTask = errors.New("artexapi: exchange was not captured for this task")

// maxExchangePages bounds the ownership check of TrafficExchange.
const maxExchangePages = 20

// TrafficExchange returns one exchange (request and response text) if it
// was captured for the task. ARTEX's exchange route is not task-scoped and
// exchange ids are guessable, so the id is checked against the task's
// traffic list for the exchange's capture second before it is returned.
func (cl *Client) TrafficExchange(ctx context.Context, taskID int64, exchangeID string) (json.RawMessage, error) {
	resp, err := cl.c.do(ctx, "GET", "/api/traffic/exchange", url.Values{"id": {exchangeID}}, nil)
	if err != nil {
		return nil, err
	}
	var meta struct {
		ID string `json:"id"`
		TS int64  `json:"ts"`
	}
	if err := json.Unmarshal(resp.Body, &meta); err != nil || meta.ID != exchangeID || meta.TS <= 0 {
		return nil, ErrExchangeNotInTask
	}
	at := time.Unix(meta.TS, 0).UTC().Format(time.RFC3339)
	for page := 0; page < maxExchangePages; page++ {
		q := url.Values{"task_id": {i64(taskID)}, "since": {at}, "until": {at}, "size": {"500"}, "page": {strconv.Itoa(page)}}
		var list TrafficPage
		if err := cl.call(ctx, "GET", "/api/traffic", q, nil, &list); err != nil {
			return nil, err
		}
		if slices.ContainsFunc(list.Exchanges, func(e TrafficExchange) bool { return e.ID == exchangeID }) {
			return json.RawMessage(resp.Body), nil
		}
		if len(list.Exchanges) < 500 {
			break
		}
	}
	return nil, ErrExchangeNotInTask
}

// TrafficBlob returns a spilled body by its SHA-256 (as referenced by an
// exchange the caller was allowed to read).
func (cl *Client) TrafficBlob(ctx context.Context, hash string) ([]byte, error) {
	resp, err := cl.c.do(ctx, "GET", "/api/traffic/blob", url.Values{"hash": {hash}}, nil)
	if err != nil {
		return nil, err
	}
	return resp.Body, nil
}

// InterceptQuery filters a task's approval requests. All zero = every item.
type InterceptQuery struct {
	Status string // pending | allowed | denied | timeout
	Page   int    // 1-based
	Size   int
}

// InterceptItems lists a task's approval requests.
func (cl *Client) InterceptItems(ctx context.Context, taskID int64, iq InterceptQuery) (*InterceptPage, error) {
	q := url.Values{}
	if iq.Status != "" {
		q.Set("status", iq.Status)
	}
	if iq.Page > 0 {
		q.Set("page", strconv.Itoa(iq.Page))
	}
	if iq.Size > 0 {
		q.Set("size", strconv.Itoa(iq.Size))
	}
	var out InterceptPage
	if err := cl.call(ctx, "GET", "/api/intercept/task/"+i64(taskID), q, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// InterceptPendingSummary returns the pending-approval summary of a task as raw JSON.
func (cl *Client) InterceptPendingSummary(ctx context.Context, taskID int64) (json.RawMessage, error) {
	return cl.raw(ctx, "/api/intercept/task/"+i64(taskID)+"/pending-summary", nil)
}

// ---- core.TaskResolver --------------------------------------------------------

// minRefresh limits how often a miss reloads the task list.
const minRefresh = time.Second

// TaskForExploration maps an exploration id to its task id from a cache of
// GET /api/tasks, reloaded on a miss (at most once per second). Deleted and
// archived tasks are not found.
func (cl *Client) TaskForExploration(ctx context.Context, explorationID int64) (int64, bool, error) {
	if explorationID <= 0 {
		return 0, false, nil
	}
	if id, ok := cl.cached(explorationID); ok {
		return id, true, nil
	}
	cl.refreshMu.Lock()
	defer cl.refreshMu.Unlock()
	if id, ok := cl.cached(explorationID); ok {
		return id, true, nil
	}
	cl.cacheMu.RLock()
	recent := cl.c.now().Sub(cl.lastRefresh) < minRefresh
	cl.cacheMu.RUnlock()
	if recent {
		return 0, false, nil
	}
	if _, err := cl.ListTasks(ctx, 0); err != nil {
		return 0, false, err
	}
	cl.cacheMu.Lock()
	cl.lastRefresh = cl.c.now()
	cl.cacheMu.Unlock()
	id, ok := cl.cached(explorationID)
	return id, ok, nil
}

func (cl *Client) cached(explorationID int64) (int64, bool) {
	cl.cacheMu.RLock()
	defer cl.cacheMu.RUnlock()
	id, ok := cl.expToTask[explorationID]
	return id, ok
}

// remember records exploration→task mappings seen in any answer.
func (cl *Client) remember(ts ...Task) {
	cl.cacheMu.Lock()
	defer cl.cacheMu.Unlock()
	for _, t := range ts {
		if t.ExplorationID > 0 && t.ID > 0 {
			cl.expToTask[t.ExplorationID] = int64(t.ID)
		}
	}
}
