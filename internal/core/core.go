// Package core holds the types and interfaces shared across artex-mcp's
// packages, so the model port, the access layer and the MCP surface can be
// built and tested independently. It has no dependencies of its own.
package core

import (
	"context"
	"time"
)

// Role is the ARTEX LLM role a Norma session belongs to.
type Role string

const (
	RoleGoals     Role = "goals"     // exp<E>-goals
	RolePlanner   Role = "planner"   // exp<E>-planner
	RoleWorker    Role = "worker"    // exp<E>-worker-i<I>
	RoleMainAgent Role = "mainagent" // exp<E>-main, exp<E>-main-s<N>
	RoleCompactor Role = "compactor" // exp<E>-compactor
	RoleBtw       Role = "btw"       // exp<E>-btw-<id> (side questions)
	RoleConv      Role = "conv"      // conv-<id> (chat conversations, not task-bound)
	RoleConnTest  Role = "conntest"  // conntest-<rand> (ARTEX "test connection")
	RoleUnknown   Role = ""
)

// RoutableRoles are the task-bound roles a route or role map can name.
var RoutableRoles = []Role{RoleGoals, RolePlanner, RoleWorker, RoleMainAgent, RoleCompactor, RoleBtw}

// Route values, as they appear in a request's model field, in routes and in brain_route.
const (
	RouteUpstream    = "upstream"
	RouteAgent       = "agent"   // any agent with session access to the task
	RouteAgentPrefix = "agent:"  // agent:<label>, one specific agent
	RouteDefault     = "default" // brain_route only: remove the override
)

// on_absent values.
const (
	AbsentUpstream = "upstream"
	AbsentWait     = "wait"
	AbsentFail     = "fail"
)

// Grant is a per-task permission (implementation plan §6.12).
type Grant string

const (
	GrantReview     Grant = "review"
	GrantTranscript Grant = "transcript"
	GrantSession    Grant = "session"
	GrantOperator   Grant = "operator"
)

// Automatic grant sources (implementation plan §6.12, "How an agent gets access to a task").
const (
	GrantSourceAddressed = "addressed" // a turn arrived with model agent:<label>, or a brain_route override named the agent
	GrantSourceCreator   = "creator"   // the agent created the task with artex_task_create
	GrantSourceToken     = "token"     // `artex-mcp token grant`
)

// Principal is an authenticated MCP client identity.
type Principal struct {
	ID          string // immutable, e.g. "p_3f9c0a…"
	Label       string // unique; named by agent:<label> routes and ARTEX profiles
	CreateTasks bool   // global permission to call artex_task_create
}

// Access answers authorization questions. Implemented by internal/auth.
// All methods are safe for concurrent use and reflect revocation immediately.
type Access interface {
	// Authenticate maps a bearer token to its principal.
	Authenticate(token string) (Principal, bool)
	Principal(id string) (Principal, bool)
	PrincipalByLabel(label string) (Principal, bool)
	// Has reports whether the principal holds g on the task.
	Has(principalID string, taskID int64, g Grant) bool
	// Tasks lists the tasks on which the principal holds g; all=true means every task.
	Tasks(principalID string, g Grant) (all bool, taskIDs []int64)
	// GrantAuto records an automatic grant and persists it. Idempotent.
	GrantAuto(ctx context.Context, principalID string, taskID int64, grants []Grant, source string) error
	// Changed returns a channel that is closed the next time policy changes
	// (reload, revocation, any grant). Waiters re-check access when it fires.
	Changed() <-chan struct{}
}

// TaskResolver maps an ARTEX exploration id (the E in exp<E>-…) to its task id
// (tasks.exploration_id is UNIQUE). Implemented by internal/artexdb.
type TaskResolver interface {
	TaskForExploration(ctx context.Context, explorationID int64) (taskID int64, ok bool, err error)
}

// RouteOverride is a per-task routing override set by brain_route.
// Role "" carries the task-wide on_absent override.
type RouteOverride struct {
	TaskID   int64
	Role     Role
	Route    string // upstream | agent | agent:<label>; "" when only OnAbsent is set
	OnAbsent string // upstream | wait | fail; "" = configured default
	SetBy    string // principal ID
	SetAt    time.Time
}

// RouteStore persists route overrides. Implemented by internal/turnlog.
type RouteStore interface {
	LoadRoutes(ctx context.Context) ([]RouteOverride, error)
	SaveRoute(ctx context.Context, r RouteOverride) error
	DeleteRoute(ctx context.Context, taskID int64, role Role) error
	DeleteTaskRoutes(ctx context.Context, taskID int64) error
}

// Turn outcome codes.
const (
	OutcomeAnswered   = "answered"   // an agent replied
	OutcomeUpstreamed = "upstreamed" // served by the upstream provider
	OutcomeFailed     = "failed"     // refused before commit (on_absent=fail, denied, upstream error status)
	OutcomeCancelled  = "cancelled"  // ARTEX went away and did not retry
	OutcomeAborted    = "aborted"    // connection aborted after headers were committed
	OutcomeLocal      = "local"      // answered locally (connection test)
)

// TurnRecord is the metadata persisted per model-port turn.
// It never carries message bodies, arguments, hashes or error text (plan §6.8).
type TurnRecord struct {
	TaskID           int64 // 0 when the request is not task-bound
	SessionID        string
	Seq              int
	PrincipalID      string // the agent that answered the turn, or held it last; "" if none did
	RouteKind        string // "upstream" | "agent" | "local"
	StartedAt        time.Time
	EndedAt          time.Time
	Outcome          string
	PromptTokens     int
	CompletionTokens int
	UsageEstimated   bool
}

// ActionRecord is the metadata persisted per MCP tool call authorization decision.
type ActionRecord struct {
	TS          time.Time
	PrincipalID string
	Operation   string // tool name, e.g. "brain_claim"
	TaskID      int64  // 0 when not task-specific
	Decision    string // "allow" | "deny"
	Outcome     string // "ok" or an enumerated error code; never free text
}

// Recorder persists audit metadata. Implemented by internal/turnlog.
type Recorder interface {
	RecordTurn(ctx context.Context, r TurnRecord) error
	RecordAction(ctx context.Context, a ActionRecord) error
}
