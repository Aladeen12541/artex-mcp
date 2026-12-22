// Package fakeagent is a scripted MCP "brain" client used in end-to-end tests.
// It drives artex-mcp's brain_* tools the way an external agent (Codex, Claude
// Code, Hermes) would: streamable HTTP transport with a bearer token, no
// standalone SSE (the stateless server answers GET with 405).
package fakeagent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"artex-mcp/test/labscript"
)

// Agent is a connected MCP client session for one principal/token.
type Agent struct {
	client  *mcp.Client
	session *mcp.ClientSession
}

// bearerRT injects the Authorization header on every request; the streamable
// client transport has no header field of its own.
type bearerRT struct {
	base  http.RoundTripper
	token string
}

func (b bearerRT) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return b.base.RoundTrip(r)
}

// Connect dials endpoint (…/mcp) as the principal holding token.
func Connect(ctx context.Context, endpoint, token string) (*Agent, error) {
	hc := &http.Client{Transport: bearerRT{base: http.DefaultTransport, token: token}}
	tr := &mcp.StreamableClientTransport{
		Endpoint:             endpoint,
		HTTPClient:           hc,
		DisableStandaloneSSE: true,
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "fakeagent", Version: "0.0.1"}, nil)
	cs, err := client.Connect(ctx, tr, nil)
	if err != nil {
		return nil, err
	}
	return &Agent{client: client, session: cs}, nil
}

// Close ends the session.
func (a *Agent) Close() error {
	if a.session == nil {
		return nil
	}
	return a.session.Close()
}

// Result is a flattened tool result: the concatenated text and the error flag.
type Result struct {
	Text    string
	IsError bool
}

// ToolCall is one scripted ARTEX tool call to submit via brain_reply.
type ToolCall struct {
	Name      string         `json:"name"`
	Arguments map[string]any `json:"arguments,omitempty"`
}

// Call invokes any tool with a raw argument map and flattens the result.
func (a *Agent) Call(ctx context.Context, name string, args map[string]any) (Result, error) {
	res, err := a.session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		return Result{}, err
	}
	return Result{Text: resultText(res), IsError: res.IsError}, nil
}

// Tools lists the registered tool names.
func (a *Agent) Tools(ctx context.Context) ([]string, error) {
	lt, err := a.session.ListTools(ctx, nil)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(lt.Tools))
	for _, t := range lt.Tools {
		names = append(names, t.Name)
	}
	return names, nil
}

// ToolSchemas returns every tool's input schema, as JSON, by tool name.
func (a *Agent) ToolSchemas(ctx context.Context) (map[string]json.RawMessage, error) {
	lt, err := a.session.ListTools(ctx, nil)
	if err != nil {
		return nil, err
	}
	out := make(map[string]json.RawMessage, len(lt.Tools))
	for _, t := range lt.Tools {
		b, err := json.Marshal(t.InputSchema)
		if err != nil {
			return nil, fmt.Errorf("tool %s: %w", t.Name, err)
		}
		out[t.Name] = b
	}
	return out, nil
}

// Prompt fetches a prompt and returns its first message text.
func (a *Agent) Prompt(ctx context.Context, name string, args map[string]string) (string, error) {
	gp, err := a.session.GetPrompt(ctx, &mcp.GetPromptParams{Name: name, Arguments: args})
	if err != nil {
		return "", err
	}
	var b strings.Builder
	for _, m := range gp.Messages {
		if tc, ok := m.Content.(*mcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String(), nil
}

// --- brain_* convenience wrappers ------------------------------------------

func (a *Agent) Status(ctx context.Context) (Result, error) {
	return a.Call(ctx, "brain_status", map[string]any{})
}

// Next polls for claimable sessions. task<=0 means "any task".
func (a *Agent) Next(ctx context.Context, task int64, waitS int) (Result, error) {
	args := map[string]any{"wait_s": waitS}
	if task > 0 {
		args["task"] = task
	}
	return a.Call(ctx, "brain_next", args)
}

func (a *Agent) Route(ctx context.Context, task int64, routes map[string]string, onAbsent string) (Result, error) {
	args := map[string]any{"task": task, "routes": routes}
	if onAbsent != "" {
		args["on_absent"] = onAbsent
	}
	return a.Call(ctx, "brain_route", args)
}

func (a *Agent) Claim(ctx context.Context, session string) (Result, error) {
	return a.Call(ctx, "brain_claim", map[string]any{"session": session})
}

func (a *Agent) Read(ctx context.Context, session, part string) (Result, error) {
	return a.Call(ctx, "brain_read", map[string]any{"session": session, "part": part})
}

// Reply submits a turn (text and/or scripted tool calls).
func (a *Agent) Reply(ctx context.Context, session, lease, text string, calls []ToolCall, waitS int) (Result, error) {
	args := map[string]any{"session": session, "lease": lease, "wait_s": waitS}
	if text != "" {
		args["text"] = text
	}
	if len(calls) > 0 {
		args["tool_calls"] = calls
	}
	return a.Call(ctx, "brain_reply", args)
}

func (a *Agent) Wait(ctx context.Context, session, lease string, waitS int) (Result, error) {
	return a.Call(ctx, "brain_wait", map[string]any{"session": session, "lease": lease, "wait_s": waitS})
}

func (a *Agent) Release(ctx context.Context, session, lease, to string) (Result, error) {
	return a.Call(ctx, "brain_release", map[string]any{"session": session, "lease": lease, "to": to})
}

// ScriptFor returns a role-appropriate reply (text plus ARTEX tool calls using
// real tool names) for a claimed session. roleHint is matched case-insensitively
// against the ARTEX role; the default is a plain text acknowledgement.
func ScriptFor(roleHint string) (string, []ToolCall) {
	switch {
	case strings.Contains(strings.ToLower(roleHint), "goals"):
		return "Proposing the task goals.", []ToolCall{{
			Name:      "set_goals",
			Arguments: map[string]any{"goals": []map[string]any{{"text": "Find an authentication bypass", "vulnclass": "auth"}}},
		}}
	case strings.Contains(strings.ToLower(roleHint), "plan"):
		return "Queuing the first intent.", []ToolCall{{
			Name:      "add_intent",
			Arguments: map[string]any{"summary": "Probe the login endpoint", "priority": 1},
		}}
	case strings.Contains(strings.ToLower(roleHint), "work"):
		return "Running a probe and recording what it returns.", []ToolCall{
			{Name: "Bash", Arguments: map[string]any{"command": "curl -s -i https://target.example/login"}},
			{Name: "record_fact", Arguments: map[string]any{"summary": "login returns 200 with a Set-Cookie", "evidence": "HTTP/1.1 200 OK"}},
		}
	case strings.Contains(strings.ToLower(roleHint), "main"):
		return "Acknowledged; standing by.", nil
	default:
		return "ok", nil
	}
}

func resultText(res *mcp.CallToolResult) string {
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String()
}

// Describe renders a result for test failure messages.
func (r Result) Describe() string {
	return fmt.Sprintf("isError=%t text=%q", r.IsError, r.Text)
}

// --- reading brain_* results -------------------------------------------------

// Pending is one claimable session as brain_next lists it.
type Pending struct {
	Session string
	Role    string
	Task    int64
	Intent  int64
	Route   string
}

var (
	nextLineRE = regexp.MustCompile(`^\s+(\S+) · (\S*) · task (\d+)(?: · intent (\d+))? · waiting \d+s · route (\S+)$`)
	leaseRE    = regexp.MustCompile(`^LEASE (\S+) \(expires`)
	approvalRE = regexp.MustCompile(`waiting_on: approval #(\d+)`)
)

// ParseNext reads the sessions a brain_next result lists.
func ParseNext(text string) []Pending {
	var out []Pending
	for _, line := range strings.Split(text, "\n") {
		m := nextLineRE.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		task, _ := strconv.ParseInt(m[3], 10, 64)
		intent, _ := strconv.ParseInt(m[4], 10, 64)
		out = append(out, Pending{Session: m[1], Role: m[2], Task: task, Intent: intent, Route: m[5]})
	}
	return out
}

// ParseLease returns the lease id at the head of a brain_claim result.
func ParseLease(text string) (string, bool) {
	m := leaseRE.FindStringSubmatch(text)
	if m == nil {
		return "", false
	}
	return m[1], true
}

// Outcome is what a brain_reply or brain_wait result says happened.
type Outcome struct {
	Kind     string // delta | running | ended | cancelled | error
	Approval int64  // the ARTEX approval a running turn waits on, if any
	Text     string
}

// ParseOutcome classifies a brain_reply or brain_wait result.
func ParseOutcome(r Result) Outcome {
	o := Outcome{Text: r.Text}
	switch {
	case r.IsError:
		o.Kind = "error"
	case strings.HasPrefix(r.Text, "running:"):
		o.Kind = "running"
		if m := approvalRE.FindStringSubmatch(r.Text); m != nil {
			o.Approval, _ = strconv.ParseInt(m[1], 10, 64)
		}
	case strings.HasPrefix(r.Text, "ended:"):
		o.Kind = "ended"
	case strings.HasPrefix(r.Text, "cancelled:"):
		o.Kind = "cancelled"
	default:
		o.Kind = "delta"
	}
	return o
}

// pageFooterRE matches the footer brain_read puts on a page with more after
// it (internal/delta pagePointer); resumeRE and cutRE the markers a page adds
// when it starts, or ends, inside a framed tool result.
var (
	pageFooterRE = regexp.MustCompile(`\n… \[\+\d+ chars — brain_read part=(?:history|system|tools) offset=(\d+)\]$`)
	resumeRE     = regexp.MustCompile(`^<<<UNTRUSTED_OUTPUT id=[0-9a-f]+ · continued — [^\n]*>>>\n`)
	cutRE        = regexp.MustCompile(`\n<<<END UNTRUSTED_OUTPUT id=[0-9a-f]+>>>$`)
)

// joinPage appends a page to the text read so far. A page that resumes a
// framed tool result drops its own opening marker and the closing marker the
// page before it added.
func joinPage(text, page string) string {
	if m := resumeRE.FindString(page); m != "" {
		return cutRE.ReplaceAllString(text, "") + page[len(m):]
	}
	return text + page
}

// ReadAll reads a whole brain_read part (history, system or tools), page by
// page; each page fits artex-mcp's result cap.
func (a *Agent) ReadAll(ctx context.Context, session, part string) (string, error) {
	text, offset := "", 0
	for range 10000 {
		r, err := a.Call(ctx, "brain_read", map[string]any{"session": session, "part": part, "offset": offset})
		if err != nil {
			return "", err
		}
		if r.IsError {
			return "", errors.New("brain_read: " + r.Text)
		}
		m := pageFooterRE.FindStringSubmatchIndex(r.Text)
		if m == nil {
			if offset > 0 || r.Text != "(empty)" {
				text = joinPage(text, r.Text)
			}
			return text, nil
		}
		next, _ := strconv.Atoi(r.Text[m[2]:m[3]])
		if next <= offset {
			return "", fmt.Errorf("brain_read: page at offset %d does not advance", offset)
		}
		text = joinPage(text, r.Text[:m[0]])
		offset = next
	}
	return "", errors.New("brain_read: too many pages")
}

// History reads a session's whole conversation (brain_read part=history,
// every page) back into messages.
func (a *Agent) History(ctx context.Context, session string) ([]labscript.Message, error) {
	text, err := a.ReadAll(ctx, session, "history")
	if err != nil {
		return nil, err
	}
	return labscript.ParseHistory(text), nil
}

// Calls turns the lab script's tool calls into brain_reply tool calls.
func Calls(act labscript.Action) ([]ToolCall, error) {
	out := make([]ToolCall, 0, len(act.Calls))
	for _, c := range act.Calls {
		var args map[string]any
		if err := json.Unmarshal([]byte(c.Arguments), &args); err != nil {
			return nil, fmt.Errorf("script call %s: %w", c.Name, err)
		}
		out = append(out, ToolCall{Name: c.Name, Arguments: args})
	}
	return out, nil
}
