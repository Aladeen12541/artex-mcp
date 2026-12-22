package artexapi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
)

// ID is an ARTEX numeric id. ARTEX writes ids as JSON strings in its DTOs
// ("12") and as numbers in some action results; both decode, and "" or null
// decode to 0.
type ID int64

// UnmarshalJSON accepts a number, a decimal string, "" or null.
func (id *ID) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if len(b) == 0 || bytes.Equal(b, []byte("null")) {
		*id = 0
		return nil
	}
	s := string(b)
	if b[0] == '"' {
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		if s == "" {
			*id = 0
			return nil
		}
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return fmt.Errorf("artexapi: id is not an integer")
	}
	*id = ID(v)
	return nil
}

// String renders the id in decimal.
func (id ID) String() string { return strconv.FormatInt(int64(id), 10) }

// Task is ARTEX's TaskDTO (the fields artex-mcp uses).
type Task struct {
	ID                 ID             `json:"id"`
	ExplorationID      int64          `json:"exploration_id"`
	Name               string         `json:"name"`
	Description        string         `json:"description"`
	Goal               string         `json:"goal"`
	Status             string         `json:"status"` // created | running | paused | done | failed
	CreatedAt          string         `json:"created_at"`
	CompletedAt        string         `json:"completed_at"`
	LastActivityUnix   int64          `json:"last_activity_unix"`
	Paused             bool           `json:"paused"`
	Queued             bool           `json:"queued"`
	Tokens             TokenTotals    `json:"tokens"`
	GoalsTotal         int            `json:"goals_total"`
	GoalsMet           int            `json:"goals_met"`
	InFlight           int            `json:"in_flight"`
	Findings           SeverityCounts `json:"findings"`
	LLMProfileIDs      []int64        `json:"llm_profile_ids"`
	ActiveLLMProfileID *int64         `json:"active_llm_profile_id"`
	LLMFailoverState   string         `json:"llm_failover_state"`
	SourceTaskIDs      []ID           `json:"source_task_ids"`
	CompanyIDs         []int64        `json:"company_ids"`
	Turbo              bool           `json:"turbo"`
	TargetGate         bool           `json:"target_gate"`
	TaskMode           string         `json:"task_mode"`
	Planning           *Planning      `json:"planning"` // task detail only
}

// TokenTotals is a whole-task token aggregate.
type TokenTotals struct {
	InputTokens      int `json:"input_tokens"`
	OutputTokens     int `json:"output_tokens"`
	CacheReadTokens  int `json:"cache_read_tokens"`
	CacheWriteTokens int `json:"cache_write_tokens"`
}

// SeverityCounts counts a task's findings by severity.
type SeverityCounts struct {
	Critical int `json:"critical"`
	High     int `json:"high"`
	Medium   int `json:"medium"`
	Low      int `json:"low"`
}

// Planning is the planner_progress state of a task.
type Planning struct {
	State       string  `json:"state"` // active | waiting | stalled | needs_attention | retrying
	Reason      string  `json:"reason"`
	Failures    int     `json:"failures"`
	NextCheckAt *string `json:"next_check_at"`
}

// TaskList is GET /api/tasks. Active is ARTEX's global active task (0 if none).
type TaskList struct {
	Tasks  []Task `json:"tasks"`
	Active ID     `json:"active"`
}

// Goal is ARTEX's GoalDTO.
type Goal struct {
	ID               ID     `json:"id"`
	Text             string `json:"text"`
	VulnClass        string `json:"vulnclass"`
	State            string `json:"state"` // open | met | abandoned
	Origin           string `json:"origin"`
	TS               string `json:"ts"`
	WaivedByOperator bool   `json:"waived_by_operator"`
	WaiverReason     string `json:"waiver_reason"`
	WaivedBy         string `json:"waived_by"`
	WaivedAt         string `json:"waived_at"`
}

// Activity is ARTEX's ActivityDTO. Metadata can carry provider error text:
// show it to authorised callers only, never log it.
type Activity struct {
	Seq              int64           `json:"seq"`
	IntentID         ID              `json:"intent_id"`
	Worker           string          `json:"worker"`
	TS               string          `json:"ts"`
	Kind             string          `json:"kind"`
	Tool             string          `json:"tool"`
	ToolUseID        string          `json:"tool_use_id"`
	IsError          bool            `json:"is_error"`
	Summary          string          `json:"summary"`
	Detail           string          `json:"detail"` // empty in lists; see ActivityDetail
	Metadata         json.RawMessage `json:"metadata"`
	SourceTaskID     ID              `json:"source_task_id"`
	Inherited        bool            `json:"inherited"`
	MainSeg          *int            `json:"main_seg"`
	InputTokens      *int            `json:"input_tokens"`
	OutputTokens     *int            `json:"output_tokens"`
	CacheReadTokens  *int            `json:"cache_read_tokens"`
	CacheWriteTokens *int            `json:"cache_write_tokens"`
}

// ActivityHistory is one page of GET /api/exploration/activity/history.
type ActivityHistory struct {
	Items          []Activity `json:"items"`
	SnapshotCursor int64      `json:"snapshot_cursor"`
	EarliestCursor int64      `json:"earliest_cursor"`
	HasMore        bool       `json:"has_more"`
}

// ActivityPage is GET /api/exploration/activity (details omitted).
type ActivityPage struct {
	Items  []Activity `json:"items"`
	Cursor int64      `json:"cursor"`
}

// Node is ARTEX's TaskNodeDTO; Payload is the node's raw JSON payload text.
type Node struct {
	ID           ID     `json:"id"`
	Type         string `json:"type"` // goal | intent | fact | finding | hint | digest | begin
	Payload      string `json:"payload"`
	Priority     int    `json:"priority"`
	State        string `json:"state"`
	Origin       string `json:"origin"`
	TS           string `json:"ts"`
	SourceTaskID ID     `json:"source_task_id"`
	Inherited    bool   `json:"inherited"`
	DeleteReason string `json:"delete_reason"`
}

// Edge is a graph edge (rel: spawns | derived_from | yields | proves | covers).
type Edge struct {
	Src ID     `json:"src"`
	Dst ID     `json:"dst"`
	Rel string `json:"rel"`
}

// NodePage is GET /api/exploration/nodes.
type NodePage struct {
	Items  []Node          `json:"items"`
	Total  int             `json:"total"`
	Page   int             `json:"page"`
	Size   int             `json:"size"`
	Edges  []Edge          `json:"edges"`
	Refs   map[string]Node `json:"refs"` // neighbours of the page's nodes, by id
	Assets json.RawMessage `json:"assets"`
}

// Graph is GET /api/exploration/graph.
type Graph struct {
	Nodes []Node `json:"nodes"`
	Edges []Edge `json:"edges"`
}

// Finding is ARTEX's FindingDTO.
type Finding struct {
	ID                    ID              `json:"id"`
	FindingID             ID              `json:"finding_id"`
	VulnClass             string          `json:"vulnclass"`
	Name                  string          `json:"name"`
	Severity              string          `json:"severity"`
	Status                string          `json:"status"`
	ReportState           string          `json:"report_state"`
	Summary               string          `json:"summary"`
	Evidence              string          `json:"evidence"`
	Report                string          `json:"report"` // detail endpoint only
	IntentID              ID              `json:"intent_id"`
	TaskID                ID              `json:"task_id"`
	SourceTaskID          ID              `json:"source_task_id"`
	Inherited             bool            `json:"inherited"`
	TrafficCount          int             `json:"traffic_count"`
	TrafficBindings       json.RawMessage `json:"traffic_bindings"`
	EvidenceVersion       int64           `json:"evidence_version"`
	ReportEvidenceVersion int64           `json:"report_evidence_version"`
	ReportStale           bool            `json:"report_stale"`
	PoELevel              int             `json:"poe_level"`
	VerificationStatus    string          `json:"verification_status"`
	VerificationNote      string          `json:"verification_note"`
	Counterevidence       string          `json:"counterevidence"`
	ConfidenceRationale   string          `json:"confidence_rationale"`
	TS                    string          `json:"ts"`
}

// TrafficExchange is one row of GET /api/traffic.
type TrafficExchange struct {
	ID          string `json:"id"`
	TS          string `json:"ts"`
	Host        string `json:"host"`
	Method      string `json:"method"`
	URL         string `json:"url"`
	Status      int    `json:"status"`
	ContentType string `json:"content_type"`
	RespLen     int    `json:"resp_len"`
	TaskID      ID     `json:"task_id"`
	Rewritten   bool   `json:"rewritten"`
}

// TrafficPage is GET /api/traffic.
type TrafficPage struct {
	Enabled   bool              `json:"enabled"`
	Total     int               `json:"total"`
	Page      int               `json:"page"`
	Size      int               `json:"size"`
	Exchanges []TrafficExchange `json:"exchanges"`
}

// InterceptItem is one approval request of a task.
type InterceptItem struct {
	ID             ID              `json:"id"`
	RuleID         ID              `json:"rule_id"`
	TaskID         ID              `json:"task_id"`
	AgentName      string          `json:"agent_name"`
	ToolName       string          `json:"tool_name"`
	ToolInput      json.RawMessage `json:"tool_input"`
	Status         string          `json:"status"` // pending | allowed | denied | timeout
	DecisionSource string          `json:"decision_source"`
	DecidedBy      string          `json:"decided_by"`
	Reason         string          `json:"reason"`
	DecidedAt      *string         `json:"decided_at"`
	CreatedAt      string          `json:"created_at"`
	RuleName       string          `json:"rule_name"`
}

// InterceptPage is GET /api/intercept/task/{id}.
type InterceptPage struct {
	Items    []InterceptItem `json:"items"`
	Total    int             `json:"total"`
	Page     int             `json:"page"`
	PageSize int             `json:"page_size"`
}

// CreateTaskRequest is the body of POST /api/tasks that artex_task_create
// can set. Turbo is always sent: ARTEX turns turbo on when it is omitted.
type CreateTaskRequest struct {
	Name           string  `json:"name,omitempty"`
	Description    string  `json:"description"`
	Goal           string  `json:"goal"`
	LLMProfileIDs  []int64 `json:"llm_profile_ids,omitempty"`
	CompanyIDs     []int64 `json:"company_ids,omitempty"`
	TimeoutSeconds int     `json:"timeout_seconds"`
	TaskMode       string  `json:"task_mode,omitempty"` // goal | coverage
	TargetGate     *bool   `json:"target_gate,omitempty"`
	Turbo          bool    `json:"turbo"`
}

// ControlResult is the answer to a task pause/resume.
type ControlResult struct {
	ID     ID     `json:"id"`
	Paused bool   `json:"paused"`
	Queued bool   `json:"queued"`
	Status string `json:"status"`
}

// ExtendResult is the answer to a task time extension.
type ExtendResult struct {
	ID               ID    `json:"id"`
	AddedSeconds     int   `json:"added_seconds"`
	TimeoutSeconds   int   `json:"timeout_seconds"`
	DeadlineAt       int64 `json:"deadline_at"` // unix seconds
	RemainingSeconds int   `json:"remaining_seconds"`
}

// IntentControlResult is the answer to an intent pause/resume/cancel.
type IntentControlResult struct {
	ID      ID     `json:"id"`
	State   string `json:"state"`
	Deleted bool   `json:"deleted"`
}

// IntentMessageResult is the answer to a message for a paused intent.
type IntentMessageResult struct {
	ID        ID     `json:"id"`
	State     string `json:"state"`
	Accepted  bool   `json:"accepted"`
	RequestID string `json:"request_id"`
}

// RerunResult is the answer to an intent rerun (Reopened is the intent id)
// or to rerun-blocked (Reopened is the number of intents).
type RerunResult struct {
	ID       ID    `json:"id"`
	Reopened int64 `json:"reopened"`
	Queued   bool  `json:"queued"`
}

// ChatResult is the answer to a main-agent message: 202 {status:accepted,
// mode:llm}, or 200 {reply, mode:rule} for a rule-based answer.
type ChatResult struct {
	Status string `json:"status"`
	Mode   string `json:"mode"`
	Reply  string `json:"reply"`
}

// DeepenResult is the answer to a finding deepen request.
type DeepenResult struct {
	TaskID   ID     `json:"task_id"`
	IntentID ID     `json:"intent_id"`
	State    string `json:"state"`
	Queued   bool   `json:"queued"`
}

// RetestResult is the answer to a retest request.
type RetestResult struct {
	Retest  json.RawMessage `json:"retest"`
	Created bool            `json:"created"`
}

// FindingPatch is the body of PATCH /api/exploration/findings/{id}; nil
// fields are left unchanged.
type FindingPatch struct {
	Status      *string `json:"status,omitempty"`
	ReportState *string `json:"report_state,omitempty"`
	Severity    *string `json:"severity,omitempty"`
	Name        *string `json:"name,omitempty"`
	VulnClass   *string `json:"vulnclass,omitempty"`
}
