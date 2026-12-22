package mcpserver

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"artex-mcp/internal/artexapi"
	"artex-mcp/internal/core"
)

// registerOperate registers the operate tools (plan §7.3). Their gates
// (plan §6.10) and the §6.12 authorization are enforced per call.
func (s *Server) registerOperate(srv *mcp.Server) {
	addTool(s, srv, &mcp.Tool{Name: "artex_task_create", Description: descArtexTaskCreate, InputSchema: artexTaskCreateSchema}, s.artexTaskCreate)
	addTool(s, srv, &mcp.Tool{Name: "artex_control", Description: descArtexControl}, s.artexControl)
	addTool(s, srv, &mcp.Tool{Name: "artex_goal", Description: descArtexGoal}, s.artexGoal)
	addTool(s, srv, &mcp.Tool{Name: "artex_chat", Description: descArtexChat}, s.artexChat)
	addTool(s, srv, &mcp.Tool{Name: "artex_finding", Description: descArtexFinding, Annotations: destructive()}, s.artexFinding)
}

// --- artex_task_create ------------------------------------------------------

// brain values of artex_task_create: which LLM chain the new task gets.
const (
	brainSelf             = "self"               // the caller's own agent profile
	brainSelfThenUpstream = "self_then_upstream" // the caller's own agent profile, then the upstream profile
	brainUpstream         = "upstream"           // only the upstream profile
	brainDefault          = "default"            // ARTEX's default chain, as when brain is omitted
)

// brainModes are the brain values in the order the input schema lists them.
var brainModes = []string{brainSelf, brainSelfThenUpstream, brainUpstream, brainDefault}

// artexTaskCreateIn is the input of artex_task_create. Its schema is
// artexTaskCreateSchema, which carries the field descriptions.
type artexTaskCreateIn struct {
	Name           string  `json:"name"`
	Goal           string  `json:"goal"`
	Description    string  `json:"description,omitempty"`
	CompanyIDs     []int64 `json:"company_ids,omitempty"`
	TimeoutSeconds *int    `json:"timeout_seconds,omitempty"`
	Brain          string  `json:"brain,omitempty"`
	LLMProfileIDs  []int64 `json:"llm_profile_ids,omitempty"`
	TaskMode       string  `json:"task_mode,omitempty"`
	TargetGate     *bool   `json:"target_gate,omitempty"`
	Turbo          bool    `json:"turbo,omitempty"`
}

// artexTaskCreateSchema is the input schema of artex_task_create. It is
// written out rather than inferred from artexTaskCreateIn, because the
// inference turns struct tags into descriptions only and brain needs an enum.
// The other properties have the types the inference gives their fields; a
// unit test keeps the properties, the required list and the enum in step
// with the code.
var artexTaskCreateSchema = json.RawMessage(`{
	"type": "object",
	"properties": {
		"name": {"type": "string", "description": "a short task name"},
		"goal": {"type": "string", "description": "the task goal (a goal or a description is required)"},
		"description": {"type": "string", "description": "longer description/scope"},
		"company_ids": {"type": ["null", "array"], "items": {"type": "integer"}},
		"timeout_seconds": {"type": ["null", "integer"]},
		"brain": {
			"type": "string",
			"enum": ["self", "self_then_upstream", "upstream", "default"],
			"description": "the task's LLM chain: self = your own ARTEX agent profile, so its turns come to you; self_then_upstream = yours, then the upstream profile as ARTEX's failover; upstream = only the upstream profile (the upstream model through artex-mcp); default = ARTEX's default chain, as when omitted. Not together with llm_profile_ids"
		},
		"llm_profile_ids": {"type": ["null", "array"], "items": {"type": "integer"}, "description": "an explicit LLM profile chain instead of brain; you may assign only your own agent profile or non-agent profiles"},
		"task_mode": {"type": "string", "description": "goal or coverage"},
		"target_gate": {"type": ["null", "boolean"]},
		"turbo": {"type": "boolean", "description": "request turbo (auto-approves ARTEX approvals); refused unless the server enables it"}
	},
	"required": ["name", "goal"],
	"additionalProperties": false
}`)

func (s *Server) artexTaskCreate(ctx context.Context, req *mcp.CallToolRequest, in artexTaskCreateIn) (*mcp.CallToolResult, any, error) {
	p, err := s.principal(req)
	if err != nil {
		return fail(err)
	}
	if !p.CreateTasks {
		s.record(ctx, p.ID, "artex_task_create", 0, decDeny, outDenied)
		return fail(errors.New("access denied: you do not have the create-tasks permission (set it with `artex-mcp token grant --create-tasks`)"))
	}
	// Turbo gate (plan §6.10).
	turbo := false
	if in.Turbo {
		if !s.cfg.Operate.AllowTurbo {
			s.record(ctx, p.ID, "artex_task_create", 0, decDeny, outGateOff)
			return fail(errors.New("turbo is refused: the operator has not enabled operate.allow_turbo (turbo auto-approves ARTEX approval requests)"))
		}
		turbo = true
	}
	// The LLM chain: brain resolves to profile ids; explicit llm_profile_ids
	// keep the profile rule (plan §6.12). Both are settled before any side effect.
	chain, outcome, err := s.taskChain(ctx, p, in)
	if err != nil {
		s.record(ctx, p.ID, "artex_task_create", 0, decDeny, outcome)
		return fail(err)
	}

	cr := artexapi.CreateTaskRequest{
		Name:          in.Name,
		Goal:          in.Goal,
		Description:   in.Description,
		CompanyIDs:    in.CompanyIDs,
		LLMProfileIDs: chain,
		TaskMode:      in.TaskMode,
		TargetGate:    in.TargetGate,
		Turbo:         turbo,
	}
	if in.TimeoutSeconds != nil {
		cr.TimeoutSeconds = *in.TimeoutSeconds
	}

	// Bracket the creation so a turn for the new task waits for its creator
	// (the goals role fires immediately): NoteCreating → POST → grant → DoneCreating.
	var taskID int64
	s.deps.Broker.NoteCreating(p.ID)
	defer func() { s.deps.Broker.DoneCreating(p.ID, taskID) }()

	task, err := s.deps.API.CreateTask(ctx, cr)
	if err != nil {
		s.record(ctx, p.ID, "artex_task_create", 0, decAllow, controlOutcome(err))
		return fail(operateError(err))
	}
	taskID = int64(task.ID)
	granted := s.deps.Access.GrantAuto(ctx, p.ID, taskID, []core.Grant{core.GrantSession, core.GrantReview, core.GrantOperator}, core.GrantSourceCreator)
	s.record(ctx, p.ID, "artex_task_create", taskID, decAllow, outOK)
	created := fmt.Sprintf("created task #%d %q (turbo %t, LLM chain %s).", taskID, task.Name, turbo, chainText(chain))
	if granted != nil {
		s.log.Warn("creator grant failed", "task", taskID, "err", granted)
		return s.textf("%s But artex-mcp could not store your access to it, so you cannot serve, read or operate it yet. The task exists and runs: do not create it again. Ask the operator to run `artex-mcp token grant --label %s --task %d session,review,operator`",
			created, p.Label, taskID)
	}
	return s.textf("%s You now hold session, review and operator access. %s", created, createdNext(in.Brain, chain))
}

// taskChain settles the LLM profile chain of a new task: the profiles brain
// resolves to, or the explicit llm_profile_ids once the profile rule allows
// them; nil means ARTEX's default chain. On failure it also returns the
// outcome code to record with the deny.
func (s *Server) taskChain(ctx context.Context, p core.Principal, in artexTaskCreateIn) ([]int64, string, error) {
	if in.Brain != "" && len(in.LLMProfileIDs) > 0 {
		return nil, outInvalid, errors.New("brain and llm_profile_ids are mutually exclusive: pass one of them, not both")
	}
	if in.Brain == "" {
		// Profile rule (plan §6.12): only the caller's own agent profile or non-agent profiles.
		if err := s.checkProfiles(ctx, p, in.LLMProfileIDs); err != nil {
			return nil, outDenied, err
		}
		return in.LLMProfileIDs, "", nil
	}
	var wantOwn, wantUpstream bool
	switch in.Brain {
	case brainDefault:
		return nil, "", nil
	case brainSelf:
		wantOwn = true
	case brainSelfThenUpstream:
		wantOwn, wantUpstream = true, true
	case brainUpstream:
		wantUpstream = true
	default:
		return nil, outInvalid, errf("unknown brain %q (use %s)", in.Brain, strings.Join(brainModes, ", "))
	}
	models, err := s.profileModels(ctx)
	if err != nil {
		return nil, outUnavailable, errf("cannot resolve brain=%s: the ARTEX profile list is unavailable, so no task was created; try again shortly", in.Brain)
	}
	var chain []int64
	if wantOwn {
		own := core.RouteAgentPrefix + p.Label
		id, ok := lowestProfile(models, own)
		if !ok {
			return nil, outNotFound, errf("brain=%s needs your ARTEX agent profile (model %s) and ARTEX has none; create it with `artex-mcp setup apply --labels %s`", in.Brain, own, p.Label)
		}
		chain = append(chain, id)
	}
	if wantUpstream {
		id, ok := lowestProfile(models, core.RouteUpstream)
		if !ok {
			return nil, outNotFound, errf("brain=%s needs the ARTEX upstream profile (model %s) and ARTEX has none; create it with `artex-mcp setup apply --labels %s`", in.Brain, core.RouteUpstream, p.Label)
		}
		chain = append(chain, id)
	}
	return chain, "", nil
}

// errNoProfileLookup means no ARTEX profile lookup is wired (Deps.Profiles).
var errNoProfileLookup = errors.New("no ARTEX profile lookup is configured")

// profileModels returns ARTEX's profile id → model map through the cached
// lookup (artexapi keeps it for 60 s).
func (s *Server) profileModels(ctx context.Context) (map[int64]string, error) {
	if s.deps.Profiles == nil {
		return nil, errNoProfileLookup
	}
	return s.deps.Profiles.ProfileModels(ctx)
}

// lowestProfile returns the lowest id among the profiles whose model is
// exactly model.
func lowestProfile(models map[int64]string, model string) (int64, bool) {
	var best int64
	found := false
	for id, m := range models {
		if m == model && (!found || id < best) {
			best, found = id, true
		}
	}
	return best, found
}

// statusLookupTimeout bounds brain_status's profile lookup, as the health
// probe bounds its ARTEX check, so a slow ARTEX cannot stall brain_status.
const statusLookupTimeout = 5 * time.Second

// ownProfileStatus names the caller's own ARTEX agent profile for
// brain_status. It never fails: a lookup error is reported in the text.
func (s *Server) ownProfileStatus(ctx context.Context, p core.Principal) string {
	ctx, cancel := context.WithTimeout(ctx, statusLookupTimeout)
	defer cancel()
	models, err := s.profileModels(ctx)
	if err != nil {
		return "unknown (the ARTEX profile list is unavailable; try again shortly)"
	}
	own := core.RouteAgentPrefix + p.Label
	if id, ok := lowestProfile(models, own); ok {
		return fmt.Sprintf("#%d (%s)", id, own)
	}
	return "none — run artex-mcp setup apply --labels " + p.Label
}

// chainText renders a task's LLM profile chain for the creation result.
func chainText(chain []int64) string {
	if len(chain) == 0 {
		return "ARTEX default"
	}
	ids := make([]string, len(chain))
	for i, id := range chain {
		ids[i] = fmt.Sprintf("#%d", id)
	}
	return strings.Join(ids, " → ")
}

// createdNext is the next-step hint after creating a task with this brain
// and chain.
func createdNext(brain string, chain []int64) string {
	switch {
	case brain == brainSelf || brain == brainSelfThenUpstream:
		return "Its turns come to you: route it if needed, then call brain_next to serve its goals turn."
	case brain == brainUpstream:
		return "Its turns go to the upstream model until you route roles to yourself with brain_route."
	case len(chain) == 0:
		return "Its turns reach you only if ARTEX's default chain uses an artex-mcp profile; brain=self routes a new task to you."
	default:
		return "Route it if needed, then call brain_next to serve its goals turn."
	}
}

// checkProfiles enforces that every assigned profile is the caller's own agent
// profile or a non-agent profile (plan §6.12). It fails closed when the profile
// lookup is unavailable.
func (s *Server) checkProfiles(ctx context.Context, p core.Principal, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	if s.deps.Profiles == nil {
		return errors.New("cannot assign llm_profile_ids: profile lookup is unavailable; omit them to use the default chain")
	}
	models, err := s.deps.Profiles.ProfileModels(ctx)
	if err != nil {
		return errors.New("cannot verify llm_profile_ids right now; try again shortly or omit them")
	}
	for _, id := range ids {
		model, ok := models[id]
		if !ok {
			return errf("llm profile %d is unknown to ARTEX", id)
		}
		switch {
		case model == core.RouteAgent:
			return errf("llm profile %d is the generic agent profile; assign your own agent:%s profile or a non-agent profile", id, p.Label)
		case strings.HasPrefix(model, core.RouteAgentPrefix):
			if label := model[len(core.RouteAgentPrefix):]; label != p.Label {
				return errf("llm profile %d belongs to agent %q, not you; assign only your own agent profile or a non-agent profile", id, label)
			}
		}
	}
	return nil
}

// --- artex_control ----------------------------------------------------------

type artexControlIn struct {
	Task    int64  `json:"task" jsonschema:"the task id"`
	Action  string `json:"action" jsonschema:"pause|resume|wake_planner|extend|pause_intent|resume_intent|cancel_intent|rerun_intent|rerun_blocked|message_intent"`
	Intent  *int64 `json:"intent,omitempty" jsonschema:"the intent id for intent actions"`
	Seconds *int   `json:"seconds,omitempty" jsonschema:"seconds to add (extend), 1..3600"`
	Message string `json:"message,omitempty" jsonschema:"message for message_intent"`
	Reason  string `json:"reason,omitempty" jsonschema:"reason for cancel_intent"`
	Mode    string `json:"mode,omitempty" jsonschema:"soft|hard for cancel_intent"`
}

func (s *Server) artexControl(ctx context.Context, req *mcp.CallToolRequest, in artexControlIn) (*mcp.CallToolResult, any, error) {
	p, err := s.principal(req)
	if err != nil {
		return fail(err)
	}
	if err := s.require(ctx, p, "artex_control", in.Task, core.GrantOperator); err != nil {
		return fail(err)
	}
	needIntent := func() (int64, error) {
		if in.Intent == nil || *in.Intent <= 0 {
			return 0, errf("action %q needs an intent id", in.Action)
		}
		return *in.Intent, nil
	}
	var msg string
	switch in.Action {
	case "pause", "resume":
		r, e := s.deps.API.ControlTask(ctx, in.Task, in.Action)
		if e == nil {
			msg = fmt.Sprintf("task %d: status %s (paused=%t queued=%t)", in.Task, r.Status, r.Paused, r.Queued)
		}
		err = e
	case "wake_planner":
		r, e := s.deps.API.ControlTask(ctx, in.Task, artexapi.TaskResumePlanning)
		if e == nil {
			msg = fmt.Sprintf("task %d planner woken (status %s)", in.Task, r.Status)
		}
		err = e
	case "extend":
		if in.Seconds == nil {
			err = errors.New("extend needs seconds (1..3600)")
			break
		}
		r, e := s.deps.API.ExtendTask(ctx, in.Task, *in.Seconds)
		if e == nil {
			msg = fmt.Sprintf("extended task %d by %ds (remaining %ds)", in.Task, r.AddedSeconds, r.RemainingSeconds)
		}
		err = e
	case "pause_intent", "resume_intent", "cancel_intent":
		iid, e := needIntent()
		if e != nil {
			err = e
			break
		}
		action := strings.TrimSuffix(in.Action, "_intent")
		r, e2 := s.deps.API.ControlIntent(ctx, in.Task, iid, action, in.Reason, in.Mode)
		if e2 == nil {
			msg = fmt.Sprintf("intent %d → %s (deleted=%t)", iid, r.State, r.Deleted)
		}
		err = e2
	case "rerun_intent":
		iid, e := needIntent()
		if e != nil {
			err = e
			break
		}
		r, e2 := s.deps.API.RerunIntent(ctx, in.Task, iid)
		if e2 == nil {
			msg = fmt.Sprintf("intent %d reopened (queued=%t)", iid, r.Queued)
		}
		err = e2
	case "rerun_blocked":
		r, e := s.deps.API.RerunBlocked(ctx, in.Task)
		if e == nil {
			msg = fmt.Sprintf("reopened %d blocked intent(s)", r.Reopened)
		}
		err = e
	case "message_intent":
		iid, e := needIntent()
		if e != nil {
			err = e
			break
		}
		r, e2 := s.deps.API.MessageIntent(ctx, in.Task, iid, in.Message, newRequestID())
		if e2 == nil {
			msg = fmt.Sprintf("message delivered to intent %d (accepted=%t)", iid, r.Accepted)
		}
		err = e2
	default:
		s.record(ctx, p.ID, "artex_control", in.Task, decDeny, outInvalid)
		return fail(errf("unknown action %q", in.Action))
	}
	if err != nil {
		s.record(ctx, p.ID, "artex_control", in.Task, decAllow, controlOutcome(err))
		return fail(controlError(err))
	}
	s.record(ctx, p.ID, "artex_control", in.Task, decAllow, outOK)
	return s.text(msg)
}

// --- artex_goal -------------------------------------------------------------

type artexGoalIn struct {
	Task      int64  `json:"task" jsonschema:"the task id"`
	Action    string `json:"action" jsonschema:"add|edit|waive|delete"`
	Goal      *int64 `json:"goal,omitempty" jsonschema:"the goal id for edit, waive or delete"`
	Text      string `json:"text,omitempty" jsonschema:"goal text for add/edit"`
	VulnClass string `json:"vulnclass,omitempty" jsonschema:"vulnerability class for add/edit; an edit without it keeps the goal's class"`
	Reason    string `json:"reason,omitempty" jsonschema:"reason for waive"`
}

// goalClass is the vulnerability class an edit sends: the one asked for, or the
// goal's current one, because ARTEX drops the class of an edit without one.
func (s *Server) goalClass(ctx context.Context, in artexGoalIn, goal int64) (string, error) {
	if strings.TrimSpace(in.VulnClass) != "" {
		return in.VulnClass, nil
	}
	goals, err := s.deps.API.TaskGoals(ctx, in.Task)
	if err != nil {
		return "", err
	}
	for _, g := range goals {
		if int64(g.ID) == goal {
			return g.VulnClass, nil
		}
	}
	return "", nil // ARTEX answers for a goal it does not have
}

func (s *Server) artexGoal(ctx context.Context, req *mcp.CallToolRequest, in artexGoalIn) (*mcp.CallToolResult, any, error) {
	p, err := s.principal(req)
	if err != nil {
		return fail(err)
	}
	if err := s.require(ctx, p, "artex_goal", in.Task, core.GrantOperator); err != nil {
		return fail(err)
	}
	needGoal := func() (int64, error) {
		if in.Goal == nil || *in.Goal <= 0 {
			return 0, errf("action %q needs a goal id", in.Action)
		}
		return *in.Goal, nil
	}
	var msg string
	switch in.Action {
	case "add":
		g, e := s.deps.API.AddGoal(ctx, in.Task, in.Text, in.VulnClass)
		if e == nil {
			msg = fmt.Sprintf("added goal #%s [%s]", g.ID, g.State)
		}
		err = e
	case "edit":
		gid, e := needGoal()
		if e != nil {
			err = e
			break
		}
		class, e := s.goalClass(ctx, in, gid)
		if e != nil {
			err = e
			break
		}
		g, e2 := s.deps.API.EditGoal(ctx, in.Task, gid, in.Text, class)
		if e2 == nil {
			msg = fmt.Sprintf("edited goal #%s (vulnclass %s)", g.ID, orDash(class))
		}
		err = e2
	case "waive", "delete":
		if !s.cfg.Operate.AllowGoalWaiveDelete {
			s.record(ctx, p.ID, "artex_goal", in.Task, decDeny, outGateOff)
			return fail(errf("%s is refused: the operator has not enabled operate.allow_goal_waive_delete (a waived goal counts as settled without proof)", in.Action))
		}
		gid, e := needGoal()
		if e != nil {
			err = e
			break
		}
		if in.Action == "waive" {
			g, e2 := s.deps.API.WaiveGoal(ctx, in.Task, gid, in.Reason)
			if e2 == nil {
				msg = fmt.Sprintf("waived goal #%s", g.ID)
			}
			err = e2
		} else {
			e2 := s.deps.API.DeleteGoal(ctx, in.Task, gid)
			if e2 == nil {
				msg = fmt.Sprintf("deleted goal #%d", gid)
			}
			err = e2
		}
	default:
		s.record(ctx, p.ID, "artex_goal", in.Task, decDeny, outInvalid)
		return fail(errf("unknown action %q", in.Action))
	}
	if err != nil {
		s.record(ctx, p.ID, "artex_goal", in.Task, decAllow, controlOutcome(err))
		return fail(controlError(err))
	}
	s.record(ctx, p.ID, "artex_goal", in.Task, decAllow, outOK)
	return s.text(msg)
}

// --- artex_chat -------------------------------------------------------------

type artexChatIn struct {
	Task    int64  `json:"task" jsonschema:"the task id"`
	Message string `json:"message,omitempty" jsonschema:"a message for the main agent"`
	Stop    bool   `json:"stop,omitempty" jsonschema:"stop the main agent's current reply instead of sending a message"`
}

func (s *Server) artexChat(ctx context.Context, req *mcp.CallToolRequest, in artexChatIn) (*mcp.CallToolResult, any, error) {
	p, err := s.principal(req)
	if err != nil {
		return fail(err)
	}
	if err := s.require(ctx, p, "artex_chat", in.Task, core.GrantOperator); err != nil {
		return fail(err)
	}
	if in.Stop {
		st, e := s.deps.API.StopChat(ctx, in.Task)
		if e != nil {
			s.record(ctx, p.ID, "artex_chat", in.Task, decAllow, controlOutcome(e))
			return fail(controlError(e))
		}
		s.record(ctx, p.ID, "artex_chat", in.Task, decAllow, outOK)
		return s.textf("main-agent chat: %s", orText(st, "stopping"))
	}
	if strings.TrimSpace(in.Message) == "" {
		s.record(ctx, p.ID, "artex_chat", in.Task, decDeny, outInvalid)
		return fail(errors.New("provide message, or stop=true"))
	}
	r, e := s.deps.API.Chat(ctx, in.Task, in.Message)
	if e != nil {
		s.record(ctx, p.ID, "artex_chat", in.Task, decAllow, controlOutcome(e))
		return fail(controlError(e))
	}
	s.record(ctx, p.ID, "artex_chat", in.Task, decAllow, outOK)
	if r.Mode == "rule" && r.Reply != "" {
		return s.textf("main agent (rule mode): %s", r.Reply)
	}
	return s.textf("message accepted by the main agent (mode %s)", orText(r.Mode, "llm"))
}

// --- artex_finding ----------------------------------------------------------

type artexFindingIn struct {
	Finding     int64  `json:"finding" jsonschema:"the finding id"`
	Action      string `json:"action" jsonschema:"deepen|retest|set_status"`
	Task        *int64 `json:"task,omitempty" jsonschema:"the finding's task (helps resolve ownership; required if you hold a wildcard grant)"`
	Description string `json:"description,omitempty" jsonschema:"description for deepen"`
	Notes       string `json:"notes,omitempty" jsonschema:"notes for retest"`
	Status      string `json:"status,omitempty" jsonschema:"new status for set_status"`
}

func (s *Server) artexFinding(ctx context.Context, req *mcp.CallToolRequest, in artexFindingIn) (*mcp.CallToolResult, any, error) {
	p, err := s.principal(req)
	if err != nil {
		return fail(err)
	}
	task, err := s.resolveFindingTask(ctx, p, core.GrantOperator, in.Finding, taskHint(in.Task))
	if err != nil {
		s.record(ctx, p.ID, "artex_finding", taskHint(in.Task), decDeny, outDenied)
		return fail(err)
	}
	var msg string
	switch in.Action {
	case "deepen":
		r, e := s.deps.API.DeepenFinding(ctx, task, in.Finding, in.Description)
		if e == nil {
			msg = fmt.Sprintf("queued a deepen intent #%s for finding #%d", r.IntentID, in.Finding)
		}
		err = e
	case "retest":
		_, e := s.deps.API.RetestFinding(ctx, task, in.Finding, in.Notes)
		if e == nil {
			msg = fmt.Sprintf("started a retest of finding #%d", in.Finding)
		}
		err = e
	case "set_status":
		if !s.cfg.Operate.AllowFindingStatus {
			s.record(ctx, p.ID, "artex_finding", task, decDeny, outGateOff)
			return fail(errors.New("set_status is refused: the operator has not enabled operate.allow_finding_status (ARTEX keeps finding-status changes human-only for its own agents)"))
		}
		if in.Status == "" {
			s.record(ctx, p.ID, "artex_finding", task, decDeny, outInvalid)
			return fail(errors.New("set_status needs status"))
		}
		st := in.Status
		_, e := s.deps.API.PatchFinding(ctx, task, in.Finding, artexapi.FindingPatch{Status: &st})
		err, msg = e, fmt.Sprintf("set finding #%d status to %s", in.Finding, in.Status)
	default:
		s.record(ctx, p.ID, "artex_finding", task, decDeny, outInvalid)
		return fail(errf("unknown action %q", in.Action))
	}
	if err != nil {
		s.record(ctx, p.ID, "artex_finding", task, decAllow, controlOutcome(err))
		return fail(controlError(err))
	}
	s.record(ctx, p.ID, "artex_finding", task, decAllow, outOK)
	return s.text(msg)
}

// --- result helpers ---------------------------------------------------------

func newRequestID() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return "amcp-" + hex.EncodeToString(b)
}

// controlError and controlOutcome handle both ARTEX errors and input errors.
func controlError(err error) error { return operateError(err) }

func controlOutcome(err error) string {
	if artexapi.StatusOf(err) != 0 {
		return outcomeFor(err)
	}
	if operateError(err) == errARTEXFailed {
		return outError
	}
	return outInvalid
}
