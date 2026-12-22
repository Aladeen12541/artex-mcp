package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"artex-mcp/internal/artexapi"
	"artex-mcp/internal/broker"
	"artex-mcp/internal/core"
	"artex-mcp/internal/session"
	"artex-mcp/internal/status"
)

// registerBrain registers the nine brain tools (plan §7.1).
func (s *Server) registerBrain(srv *mcp.Server) {
	addTool(s, srv, &mcp.Tool{Name: "brain_status", Description: descBrainStatus, Annotations: readOnly()}, s.brainStatus)
	addTool(s, srv, &mcp.Tool{Name: "brain_route", Description: descBrainRoute, Annotations: idempotent()}, s.brainRoute)
	addTool(s, srv, &mcp.Tool{Name: "brain_next", Description: descBrainNext, Annotations: idempotent()}, s.brainNext)
	addTool(s, srv, &mcp.Tool{Name: "brain_claim", Description: descBrainClaim}, s.brainClaim)
	addTool(s, srv, &mcp.Tool{Name: "brain_read", Description: descBrainRead, Annotations: readOnly()}, s.brainRead)
	addTool(s, srv, &mcp.Tool{Name: "brain_tool_schema", Description: descBrainToolSchema, Annotations: readOnly()}, s.brainToolSchema)
	s.tools["brain_reply"] = true // brainReplyRaw marks the calls it decodes as entered
	srv.AddTool(&mcp.Tool{Name: "brain_reply", Description: descBrainReply, InputSchema: brainReplySchema}, s.brainReplyRaw)
	addTool(s, srv, &mcp.Tool{Name: "brain_wait", Description: descBrainWait, Annotations: readOnly()}, s.brainWait)
	addTool(s, srv, &mcp.Tool{Name: "brain_release", Description: descBrainRelease, Annotations: idempotent()}, s.brainRelease)
}

// --- brain_status -----------------------------------------------------------

type emptyIn struct{}

func (s *Server) brainStatus(ctx context.Context, req *mcp.CallToolRequest, _ emptyIn) (*mcp.CallToolResult, any, error) {
	p, err := s.principal(req)
	if err != nil {
		return fail(err)
	}
	snap := s.deps.Broker.Status(p)
	s.record(ctx, p.ID, "brain_status", 0, decAllow, outOK)

	var l lines
	if s.deps.Health != nil {
		h := s.deps.Health(ctx)
		l.add("health: ARTEX=%s db=%s", okword(h.ArtexOK), dbword(h))
	}
	l.add("your ARTEX profile: %s", s.ownProfileStatus(ctx, p))
	l.add("attached labels: %s", joinOrNone(snap.AttachedLabels))
	l.add("active leases: %d", snap.Leases)
	if len(snap.Pending) == 0 {
		l.add("pending turns: none")
	} else {
		l.add("pending turns (%d):", len(snap.Pending))
		for _, t := range snap.Pending {
			l.add("  %s · task %d · %s · %s · waiting %ds", t.Session, t.TaskID, t.Role, t.State, t.WaitingSecs)
		}
	}
	if len(snap.Pinned) == 0 {
		l.add("pinned to upstream: none")
	} else {
		l.add("pinned to upstream (%d; every turn of these sessions goes to the upstream):", len(snap.Pinned))
		for _, ps := range snap.Pinned {
			l.add("  %s · task %d · %s · since %s", ps.Session, ps.TaskID, ps.Role, ps.Since.UTC().Format(time.RFC3339))
		}
	}
	if len(snap.Routes) > 0 {
		l.add("routes:")
		for _, r := range sortRoutes(snap.Routes) {
			l.add("  task %d · %s → %s%s", r.TaskID, roleLabel(r.Role), orDash(r.Route), onAbsentSuffix(r.OnAbsent))
		}
	}
	return s.text(l.String())
}

// --- brain_route ------------------------------------------------------------

type brainRouteIn struct {
	Task     int64             `json:"task" jsonschema:"the task id whose routes to set"`
	Routes   map[string]string `json:"routes,omitempty" jsonschema:"role → upstream|agent|agent:<label>|default (default removes the override); roles: goals, planner, worker, mainagent, compactor, btw"`
	OnAbsent string            `json:"on_absent,omitempty" jsonschema:"task-wide fallback when no agent is attached: upstream|wait|fail"`
}

func (s *Server) brainRoute(ctx context.Context, req *mcp.CallToolRequest, in brainRouteIn) (*mcp.CallToolResult, any, error) {
	p, err := s.principal(req)
	if err != nil {
		return fail(err)
	}
	if in.Task <= 0 {
		s.record(ctx, p.ID, "brain_route", in.Task, decDeny, outInvalid)
		return fail(errors.New("a valid task id is required"))
	}
	routes := make(map[core.Role]string, len(in.Routes))
	for k, v := range in.Routes {
		role := core.Role(k)
		if !slices.Contains(core.RoutableRoles, role) {
			s.record(ctx, p.ID, "brain_route", in.Task, decDeny, outInvalid)
			return fail(errf("unknown role %q (use goals, planner, worker, mainagent, compactor or btw)", k))
		}
		routes[role] = v
	}
	eff, err := s.deps.Broker.SetRoute(ctx, p, in.Task, routes, in.OnAbsent)
	if err != nil {
		// SetRoute denies without operator access and validates the values.
		if strings.Contains(err.Error(), "access denied") {
			s.record(ctx, p.ID, "brain_route", in.Task, decDeny, outDenied)
		} else {
			s.record(ctx, p.ID, "brain_route", in.Task, decDeny, outInvalid)
		}
		return fail(err)
	}
	s.record(ctx, p.ID, "brain_route", in.Task, decAllow, outOK)
	var l lines
	l.add("routes for task %d:", in.Task)
	if len(eff) == 0 {
		l.add("  (no overrides; configured defaults apply)")
	}
	roles := make([]core.Role, 0, len(eff))
	for r := range eff {
		roles = append(roles, r)
	}
	sort.Slice(roles, func(i, j int) bool { return roles[i] < roles[j] })
	for _, r := range roles {
		l.add("  %s → %s", roleLabel(r), eff[r])
	}
	return s.text(l.String())
}

// --- brain_next -------------------------------------------------------------

type brainNextIn struct {
	Task  *int64   `json:"task,omitempty" jsonschema:"only sessions of this task"`
	Roles []string `json:"roles,omitempty" jsonschema:"only these roles: goals, planner, worker, mainagent, compactor, btw"`
	WaitS *int     `json:"wait_s,omitempty" jsonschema:"long-poll up to this many seconds (capped at 40)"`
}

func (s *Server) brainNext(ctx context.Context, req *mcp.CallToolRequest, in brainNextIn) (*mcp.CallToolResult, any, error) {
	p, err := s.principal(req)
	if err != nil {
		return fail(err)
	}
	var f broker.Filter
	if in.Task != nil {
		f.TaskID = *in.Task
	}
	for _, r := range in.Roles {
		role := core.Role(r)
		if !slices.Contains(core.RoutableRoles, role) {
			s.record(ctx, p.ID, "brain_next", f.TaskID, decDeny, outInvalid)
			return fail(errf("unknown role %q", r))
		}
		f.Roles = append(f.Roles, role)
	}
	sums, err := s.deps.Broker.Next(ctx, p, f, waitDur(in.WaitS))
	if err != nil {
		return fail(err)
	}
	s.record(ctx, p.ID, "brain_next", f.TaskID, decAllow, outOK)
	if len(sums) == 0 {
		return s.text("no claimable sessions for you right now; call brain_next again to keep polling")
	}
	rows := make([]string, len(sums))
	for i, su := range sums {
		intent := ""
		if su.IntentID > 0 {
			intent = fmt.Sprintf(" · intent %d", su.IntentID)
		}
		rows[i] = fmt.Sprintf("  %s · %s · task %d%s · waiting %ds · route %s", su.Session, su.Role, su.TaskID, intent, su.WaitingSecs, su.Route)
		if su.Summary != "" && su.Summary != string(su.Role) {
			rows[i] += "\n      " + oneLine(su.Summary, 120)
		}
	}
	return s.text(fitRows(s.viewCap(), len(rows), func(n int) string {
		var l lines
		held := len(rows) - n
		if held > 0 {
			l.add("%d of %d claimable session(s):", n, len(rows))
		} else {
			l.add("%d claimable session(s):", n)
		}
		for _, r := range rows[:n] {
			l.add("%s", r)
		}
		if held > 0 {
			l.add("more: %d session(s) not shown: brain_next lists them again, or narrow it with task or roles", held)
		}
		l.add("NEXT: brain_claim(session) to take a lease and read the turn")
		return l.String()
	}))
}

// --- brain_claim ------------------------------------------------------------

type brainClaimIn struct {
	Session string `json:"session" jsonschema:"the session id from brain_next"`
}

func (s *Server) brainClaim(ctx context.Context, req *mcp.CallToolRequest, in brainClaimIn) (*mcp.CallToolResult, any, error) {
	p, err := s.principal(req)
	if err != nil {
		return fail(err)
	}
	task := s.taskOfSession(ctx, in.Session)
	lease, expiry, view, err := s.deps.Broker.Claim(ctx, p, in.Session)
	if err != nil {
		s.record(ctx, p.ID, "brain_claim", task, decDeny, brokerOutcome(err))
		return fail(err)
	}
	s.record(ctx, p.ID, "brain_claim", task, decAllow, outOK)
	return s.textf("LEASE %s (expires %s)\n\n%s", lease, expiry.UTC().Format(time.RFC3339), view)
}

// --- brain_read -------------------------------------------------------------

type brainReadIn struct {
	Session    string `json:"session" jsonschema:"the session id"`
	Part       string `json:"part" jsonschema:"system|tools|history|message"`
	Index      *int   `json:"index,omitempty" jsonschema:"message index when part=message"`
	Offset     *int   `json:"offset,omitempty" jsonschema:"character offset into the part"`
	LimitChars *int   `json:"limit_chars,omitempty" jsonschema:"characters to return (default view budget)"`
}

func (s *Server) brainRead(ctx context.Context, req *mcp.CallToolRequest, in brainReadIn) (*mcp.CallToolResult, any, error) {
	p, err := s.principal(req)
	if err != nil {
		return fail(err)
	}
	switch in.Part {
	case "system", "tools", "history", "message":
	default:
		s.record(ctx, p.ID, "brain_read", s.taskOfSession(ctx, in.Session), decDeny, outInvalid)
		return fail(errors.New("part must be system, tools, history or message"))
	}
	page, err := s.deps.Broker.Read(p, in.Session, in.Part, derefInt(in.Index), derefInt(in.Offset), derefInt(in.LimitChars))
	task := s.taskOfSession(ctx, in.Session)
	if err != nil {
		s.record(ctx, p.ID, "brain_read", task, decDeny, brokerOutcome(err))
		return fail(err)
	}
	s.record(ctx, p.ID, "brain_read", task, decAllow, outOK)
	return s.text(page)
}

// --- brain_tool_schema ------------------------------------------------------

type brainToolSchemaIn struct {
	Session string   `json:"session" jsonschema:"the session id"`
	Names   []string `json:"names" jsonschema:"tool names to fetch full JSON schemas for"`
}

func (s *Server) brainToolSchema(ctx context.Context, req *mcp.CallToolRequest, in brainToolSchemaIn) (*mcp.CallToolResult, any, error) {
	p, err := s.principal(req)
	if err != nil {
		return fail(err)
	}
	if len(in.Names) == 0 {
		return fail(errors.New("name at least one tool"))
	}
	out, err := s.deps.Broker.ToolSchema(p, in.Session, in.Names)
	task := s.taskOfSession(ctx, in.Session)
	if err != nil {
		s.record(ctx, p.ID, "brain_tool_schema", task, decDeny, brokerOutcome(err))
		return fail(err)
	}
	s.record(ctx, p.ID, "brain_tool_schema", task, decAllow, outOK)
	return s.text(out)
}

// --- brain_reply / brain_wait ----------------------------------------------

type toolCallIn struct {
	Name      string          `json:"name" jsonschema:"the tool name, which must be one ARTEX offered this turn"`
	Arguments json.RawMessage `json:"arguments,omitempty" jsonschema:"the tool arguments as a JSON object"`
}

// brainReplySchema is the input schema of brain_reply. It is written out
// because inference types json.RawMessage as an array of bytes, which made
// the SDK refuse every tool call whose arguments were a JSON object before
// the handler ran. arguments is a JSON object (listed first: client schema
// converters that collapse a type list keep the first type); a string
// holding one, the OpenAI wire form, is accepted too. A unit test keeps it in
// step with brainReplyIn.
var brainReplySchema = json.RawMessage(`{
	"type": "object",
	"properties": {
		"session": {"type": "string", "description": "the session id"},
		"lease": {"type": "string", "description": "the lease id from brain_claim"},
		"text": {"type": "string", "description": "assistant text for this turn"},
		"rationale": {"type": "string", "description": "reasoning shown in ARTEX's activity view"},
		"tool_calls": {
			"type": ["null", "array"],
			"description": "tool calls to run this turn",
			"items": {
				"type": "object",
				"properties": {
					"name": {"type": "string", "description": "the tool name, which must be one ARTEX offered this turn"},
					"arguments": {"type": ["object", "string"], "additionalProperties": true, "description": "the tool arguments as a JSON object (a string holding a JSON object is accepted too)"}
				},
				"required": ["name"],
				"additionalProperties": false
			}
		},
		"force": {"type": "boolean", "description": "skip JSON-schema validation of tool arguments (names are still checked)"},
		"wait_s": {"type": ["null", "integer"], "description": "wait up to this many seconds for the next turn (capped at 40)"}
	},
	"required": ["session", "lease"],
	"additionalProperties": false
}`)

// brainReplyRaw decodes brain_reply's arguments itself instead of leaving it
// to the SDK, whose schema-validation errors quote the refused value back:
// tool arguments may carry anything, so no error here repeats a value. It
// then runs brainReply as the typed wrapper would.
func (s *Server) brainReplyRaw(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	var raw json.RawMessage
	if req.Params != nil {
		raw = req.Params.Arguments
	}
	in, path, err := decodeBrainReply(raw)
	if err != nil {
		refuseAt(ctx, path) // audited as refused before the tool ran
		var res mcp.CallToolResult
		res.SetError(err)
		return &res, nil
	}
	enter(ctx)
	res, _, err := s.brainReply(ctx, req, in)
	if err != nil {
		if wire, ok := err.(*jsonrpc.Error); ok {
			return nil, wire
		}
		var r mcp.CallToolResult
		r.SetError(err)
		return &r, nil
	}
	if res == nil {
		res = &mcp.CallToolResult{}
	}
	return res, nil
}

// decodeBrainReply checks brain_reply's arguments against brainReplySchema
// and decodes them. Errors name the field and the expected shape, never the
// value; path is the JSON pointer of the argument at fault, for the audit
// ("" when there is no argument to name).
//
// The tool calls are checked one at a time first, so that the index of the
// one at fault comes from here: encoding/json's error path holds it only
// from Go 1.27 on ("tool_calls.1.name", before that "tool_calls.name"), and
// neither the audit path nor the error may depend on the Go version.
func decodeBrainReply(raw json.RawMessage) (in brainReplyIn, path string, err error) {
	var calls struct {
		ToolCalls []json.RawMessage `json:"tool_calls"`
	}
	if json.Unmarshal(raw, &calls) == nil { // else the full decode below says why
		for i, rc := range calls.ToolCalls {
			if path, err := decodeToolCall(rc, i); err != nil {
				return in, path, err
			}
		}
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		var te *json.UnmarshalTypeError
		switch {
		case errors.As(err, &te) && te.Field != "":
			return in, fieldPointer(te.Field), fmt.Errorf("brain_reply: %s must be %s", te.Field, shapeOf(te.Type))
		case errors.As(err, &te):
			return in, "", errors.New("brain_reply: the arguments must be a JSON object")
		case strings.HasPrefix(err.Error(), "json: unknown field "):
			return in, "", fmt.Errorf("brain_reply: %s is not a brain_reply argument", strings.TrimPrefix(err.Error(), "json: unknown field "))
		case errors.Is(err, io.EOF):
			return in, "", errors.New("brain_reply: session and lease are required")
		default:
			return in, "", errors.New("brain_reply: the arguments are not valid JSON")
		}
	}
	if in.Session == "" || in.Lease == "" {
		return in, "", errors.New("brain_reply: session and lease are required")
	}
	for i, c := range in.ToolCalls {
		if c.Name == "" {
			return in, fmt.Sprintf("/tool_calls/%d/name", i), fmt.Errorf("brain_reply: tool_calls[%d].name is required", i)
		}
	}
	return in, "", nil
}

// decodeToolCall checks tool_calls[i] on its own, so that its errors and
// path carry the index i. Like decodeBrainReply it never repeats a value.
func decodeToolCall(raw json.RawMessage, i int) (path string, err error) {
	var c toolCallIn
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	err = dec.Decode(&c)
	if err == nil {
		return "", nil
	}
	at := fmt.Sprintf("/tool_calls/%d", i)
	var te *json.UnmarshalTypeError
	switch {
	case errors.As(err, &te) && te.Field != "":
		return at + fieldPointer(te.Field), fmt.Errorf("brain_reply: tool_calls[%d].%s must be %s", i, te.Field, shapeOf(te.Type))
	case errors.As(err, &te):
		return at, fmt.Errorf("brain_reply: tool_calls[%d] must be an object", i)
	case strings.HasPrefix(err.Error(), "json: unknown field "):
		return "", fmt.Errorf("brain_reply: %s is not a field of tool_calls[%d]", strings.TrimPrefix(err.Error(), "json: unknown field "), i)
	default:
		return at, fmt.Errorf("brain_reply: tool_calls[%d] is not valid JSON", i)
	}
}

// fieldPointer turns encoding/json's dotted field path ("wait_s", or from
// Go 1.27 on "tool_calls.0.name": argument names and indices) into a JSON
// pointer, up to the first part that is neither.
func fieldPointer(field string) string {
	var segs []string
	for _, seg := range strings.Split(field, ".") {
		if !argNameRE.MatchString(seg) && !indexRE.MatchString(seg) {
			break
		}
		segs = append(segs, seg)
	}
	return pointer(segs)
}

// shapeOf names the JSON shape of a Go type for an error message.
func shapeOf(t reflect.Type) string {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch t.Kind() {
	case reflect.String:
		return "a string"
	case reflect.Bool:
		return "a boolean"
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return "an integer"
	case reflect.Slice, reflect.Array:
		return "an array"
	default:
		return "an object"
	}
}

// callArguments returns tool call i's arguments as the compact JSON object
// text ARTEX receives: an object, or a string holding one. Absent or null
// arguments, or an empty string, are {}. Anything else is refused without
// repeating the value.
func callArguments(i int, raw json.RawMessage) (string, error) {
	shapeErr := fmt.Errorf("tool_calls[%d].arguments must be a JSON object, or a string holding one", i)
	text := bytes.TrimSpace(raw)
	if len(text) == 0 || string(text) == "null" {
		return "{}", nil
	}
	if text[0] == '"' {
		var inner string
		if err := json.Unmarshal(text, &inner); err != nil {
			return "", shapeErr
		}
		if text = bytes.TrimSpace([]byte(inner)); len(text) == 0 {
			return "{}", nil
		}
	}
	if text[0] != '{' {
		return "", shapeErr
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(text, &obj); err != nil {
		return "", shapeErr
	}
	var out bytes.Buffer
	if err := json.Compact(&out, text); err != nil {
		return "", shapeErr
	}
	return out.String(), nil
}

type brainReplyIn struct {
	Session   string       `json:"session" jsonschema:"the session id"`
	Lease     string       `json:"lease" jsonschema:"the lease id from brain_claim"`
	Text      string       `json:"text,omitempty" jsonschema:"assistant text for this turn"`
	Rationale string       `json:"rationale,omitempty" jsonschema:"reasoning shown in ARTEX's activity view"`
	ToolCalls []toolCallIn `json:"tool_calls,omitempty" jsonschema:"tool calls to run this turn"`
	Force     bool         `json:"force,omitempty" jsonschema:"skip JSON-schema validation of tool arguments (names are still checked)"`
	WaitS     *int         `json:"wait_s,omitempty" jsonschema:"wait up to this many seconds for the next turn (capped at 40)"`
}

func (s *Server) brainReply(ctx context.Context, req *mcp.CallToolRequest, in brainReplyIn) (*mcp.CallToolResult, any, error) {
	p, err := s.principal(req)
	if err != nil {
		return fail(err)
	}
	calls := make([]broker.ToolCall, len(in.ToolCalls))
	for i, c := range in.ToolCalls {
		args, err := callArguments(i, c.Arguments)
		if err != nil {
			return fail(err)
		}
		calls[i] = broker.ToolCall{Name: c.Name, Arguments: args}
	}
	r := broker.Reply{Text: in.Text, Rationale: in.Rationale, ToolCalls: calls, Force: in.Force}
	res, err := s.deps.Broker.Answer(p, in.Session, in.Lease, r)
	if err != nil || res.Kind != "delivered" {
		return s.finishWait(ctx, p, "brain_reply", in.Session, res, err)
	}
	// ARTEX has the reply from here on: audit it now, not after a wait that
	// the client may not sit out.
	s.record(ctx, p.ID, "brain_reply", s.taskOfSession(context.WithoutCancel(ctx), in.Session), decAllow, outOK)
	res, err = s.deps.Broker.Wait(ctx, p, in.Session, in.Lease, waitDur(in.WaitS))
	if err != nil {
		return fail(fmt.Errorf("your reply was delivered, but waiting for the next turn failed: %w", err))
	}
	return s.renderWait(ctx, p, in.Session, res)
}

type brainWaitIn struct {
	Session string `json:"session" jsonschema:"the session id"`
	Lease   string `json:"lease" jsonschema:"the lease id from brain_claim"`
	WaitS   *int   `json:"wait_s,omitempty" jsonschema:"wait up to this many seconds (capped at 40)"`
}

func (s *Server) brainWait(ctx context.Context, req *mcp.CallToolRequest, in brainWaitIn) (*mcp.CallToolResult, any, error) {
	p, err := s.principal(req)
	if err != nil {
		return fail(err)
	}
	res, err := s.deps.Broker.Wait(ctx, p, in.Session, in.Lease, waitDur(in.WaitS))
	return s.finishWait(ctx, p, "brain_wait", in.Session, res, err)
}

// finishWait records and renders a broker WaitResult.
func (s *Server) finishWait(ctx context.Context, p core.Principal, op, sessionID string, res broker.WaitResult, err error) (*mcp.CallToolResult, any, error) {
	task := s.taskOfSession(context.WithoutCancel(ctx), sessionID)
	if err != nil {
		s.record(ctx, p.ID, op, task, decDeny, brokerOutcome(err))
		return fail(err)
	}
	outcome := outOK
	if op == "brain_reply" { // not delivered: the turn was gone
		outcome = outConflict
	}
	s.record(ctx, p.ID, op, task, decAllow, outcome)
	return s.renderWait(ctx, p, sessionID, res)
}

func (s *Server) renderWait(ctx context.Context, p core.Principal, sessionID string, res broker.WaitResult) (*mcp.CallToolResult, any, error) {
	switch res.Kind {
	case "delta":
		// Views leave room for these lines (the broker's resultOverhead).
		head := ""
		if res.Repeat {
			head = "YOUR TURN: ARTEX still waits for your brain_reply to this turn, which you have seen before.\n"
		}
		return s.text(head + waitingLine(res.Waiting) + res.Text)
	case "running":
		return s.text(s.renderRunning(ctx, p, sessionID, res))
	case "ended":
		return s.text("ended: the turn finished with a text-only reply and no follow-up. Call brain_release(session, lease, queue) to free the session.")
	case "cancelled":
		return s.textf("cancelled: %s. Your lease on this session is over; go back to brain_next.", strings.TrimSuffix(orText(res.Reason, "ARTEX ended the turn"), "."))
	default:
		return s.text(res.Kind)
	}
}

// waitingLine tells an agent busy in one session that others wait for it.
func waitingLine(n int) string {
	if n == 0 {
		return ""
	}
	return fmt.Sprintf("ALSO WAITING: %d other session(s) you may serve have no agent yet (brain_next lists them).\n", n)
}

// renderRunning enriches a running result with waiting_on, matching ARTEX's
// pending approval items to the tool calls in flight (plan decision 5). Once
// no turn has come for a while it also checks in ARTEX that one still can.
func (s *Server) renderRunning(ctx context.Context, p core.Principal, sessionID string, res broker.WaitResult) string {
	id, task := session.Parse(sessionID), s.taskOfSession(ctx, sessionID)
	note := ""
	if task > 0 && res.Since >= checkRunningAfter {
		var over string
		if over, note = s.runState(ctx, p, id, task); over != "" {
			return "ended: " + over + ", so no further turn will come for this session. Call brain_release(session, lease, queue), then brain_next."
		}
	}
	var l lines
	if len(res.InFlight) > 0 {
		l.add("running: ARTEX is executing this turn's tool call(s). Call brain_wait to continue.")
	} else {
		l.add("running: ARTEX has not answered yet. Call brain_wait to continue.")
	}
	if res.Since >= checkRunningAfter {
		l.add("no new turn for %s", res.Since.Round(time.Second))
	}
	if note != "" {
		l.add("note: %s", note)
	}
	names := make([]string, 0, len(res.InFlight))
	for _, c := range res.InFlight {
		names = append(names, c.Name)
	}
	if len(names) > 0 {
		l.add("in flight: %s", strings.Join(names, ", "))
		waitingOn := "tool " + strings.Join(names, ", ")
		if task > 0 {
			if id, name, ok := s.matchApproval(ctx, task, res.InFlight); ok {
				waitingOn = fmt.Sprintf("approval #%d (tool %s) — a human must decide it in ARTEX", id, name)
			}
		}
		l.add("waiting_on: %s", waitingOn)
	}
	return l.String() + waitingLine(res.Waiting)
}

// matchApproval finds a pending intercept item whose tool and input match a
// call in flight.
func (s *Server) matchApproval(ctx context.Context, task int64, inflight []broker.ToolCall) (int64, string, bool) {
	items, _, err := pendingApprovals(ctx, s.deps.API, task, approvalCap)
	if err != nil {
		return 0, "", false
	}
	var nameOnly *artexapi.InterceptItem
	for i := range items {
		it := &items[i]
		if it.Status != "pending" {
			continue
		}
		for _, c := range inflight {
			if it.ToolName != c.Name {
				continue
			}
			if jsonEqual(it.ToolInput, []byte(c.Arguments)) {
				return int64(it.ID), it.ToolName, true
			}
			if nameOnly == nil {
				nameOnly = it
			}
		}
	}
	if nameOnly != nil {
		return int64(nameOnly.ID), nameOnly.ToolName, true
	}
	return 0, "", false
}

// --- brain_release ----------------------------------------------------------

type brainReleaseIn struct {
	Session string `json:"session" jsonschema:"the session id"`
	Lease   string `json:"lease" jsonschema:"the lease id"`
	To      string `json:"to" jsonschema:"queue (the pending turn goes back to the queue for any eligible agent) or upstream (the pending turn and every later turn of the session go to the configured upstream)"`
}

func (s *Server) brainRelease(ctx context.Context, req *mcp.CallToolRequest, in brainReleaseIn) (*mcp.CallToolResult, any, error) {
	p, err := s.principal(req)
	if err != nil {
		return fail(err)
	}
	task := s.taskOfSession(ctx, in.Session)
	if err := s.deps.Broker.Release(ctx, p, in.Session, in.Lease, in.To); err != nil {
		s.record(ctx, p.ID, "brain_release", task, decDeny, brokerOutcome(err))
		return fail(err)
	}
	s.record(ctx, p.ID, "brain_release", task, decAllow, outOK)
	if in.To == "upstream" {
		return s.textf("released session %s to the upstream: its pending turn and every later turn go to the configured upstream (brain_status lists it as pinned)", in.Session)
	}
	return s.textf("released session %s to the queue: any eligible agent can claim its pending turn, or its next one if none is pending", in.Session)
}

// --- helpers ----------------------------------------------------------------

// brokerOutcome maps a broker error to an enumerated outcome code.
func brokerOutcome(err error) string {
	if err == nil {
		return outOK
	}
	msg := err.Error()
	switch {
	case strings.Contains(msg, "access denied"):
		return outDenied
	case strings.Contains(msg, "lease"), strings.HasPrefix(msg, "turn changed"):
		return outConflict
	case strings.Contains(msg, "unknown session"), strings.Contains(msg, "no open turn"):
		return outNotFound
	default:
		return outInvalid
	}
}

func jsonEqual(a, b []byte) bool {
	var va, vb any
	if json.Unmarshal(a, &va) != nil || json.Unmarshal(b, &vb) != nil {
		return false
	}
	na, _ := json.Marshal(va)
	nb, _ := json.Marshal(vb)
	return string(na) == string(nb)
}

func okword(ok bool) string {
	if ok {
		return "ok"
	}
	return "unreachable"
}

func dbword(h status.Health) string {
	if !h.DBConfigured {
		return "off"
	}
	return okword(h.DBOK)
}

func sortRoutes(rs []core.RouteOverride) []core.RouteOverride {
	cp := append([]core.RouteOverride(nil), rs...)
	sort.Slice(cp, func(i, j int) bool {
		if cp[i].TaskID != cp[j].TaskID {
			return cp[i].TaskID < cp[j].TaskID
		}
		return cp[i].Role < cp[j].Role
	})
	return cp
}

func roleLabel(r core.Role) string {
	if r == "" {
		return "(task-wide)"
	}
	return string(r)
}

func onAbsentSuffix(oa string) string {
	if oa == "" {
		return ""
	}
	return " (on_absent=" + oa + ")"
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func orText(s, fallback string) string {
	if strings.TrimSpace(s) == "" {
		return fallback
	}
	return s
}

func joinOrNone(s []string) string {
	if len(s) == 0 {
		return "(none)"
	}
	return strings.Join(s, ", ")
}

func oneLine(s string, max int) string {
	s = strings.ReplaceAll(strings.ReplaceAll(s, "\n", " "), "\r", " ")
	if len(s) > max {
		for max > 0 && !utf8.RuneStart(s[max]) {
			max--
		}
		return s[:max] + "…"
	}
	return s
}
