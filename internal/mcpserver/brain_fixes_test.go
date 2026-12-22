package mcpserver

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"artex-mcp/internal/broker"
	"artex-mcp/internal/oai"
	"artex-mcp/internal/session"
	"artex-mcp/test/fakeagent"
)

// turnRequest builds a model-port request: a system prompt, rounds of Bash
// calls with results of resultChars, and a final pending result.
func turnRequest(t *testing.T, rounds, resultChars int, pending string) *oai.Request {
	t.Helper()
	msgs := []map[string]any{
		{"role": "system", "content": strings.Repeat("You are the worker.\n", 800)},
		{"role": "user", "content": "enumerate"},
	}
	call := func(id string) map[string]any {
		return map[string]any{"role": "assistant", "tool_calls": []map[string]any{{"id": id, "type": "function", "function": map[string]any{"name": "Bash", "arguments": "{}"}}}}
	}
	for i := 0; i < rounds; i++ {
		id := fmt.Sprintf("call_%d", i)
		msgs = append(msgs, call(id), map[string]any{"role": "tool", "tool_call_id": id, "content": strings.Repeat("r", resultChars)})
	}
	msgs = append(msgs, call("call_last"), map[string]any{"role": "tool", "tool_call_id": "call_last", "content": pending})
	body, err := json.Marshal(map[string]any{
		"model": "agent", "stream": true, "messages": msgs,
		"tools": []map[string]any{{"type": "function", "function": map[string]any{"name": "Bash", "parameters": map[string]any{"type": "object"}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	req, err := oai.DecodeRequest(body)
	if err != nil {
		t.Fatal(err)
	}
	return req
}

// Over MCP: a huge claim view fits one result uncut; a reply to a replaced
// turn is refused as a conflict until brain_wait shows the new turn; a release
// to the upstream says what it does and brain_status lists the pinned session.
func TestBrainFixesOverMCP(t *testing.T) {
	var brk *broker.Broker
	rig := newRigWith(t, func(d *Deps) { brk = d.Broker })
	a := rig.connect(t, "tok-codex") // session access on task 1 (exploration 101)
	ctx := t.Context()
	const sess = "exp101-worker-i5"
	reg := func(req *oai.Request, hash string) {
		brk.Register(broker.RegisterReq{Session: session.Parse(sess), TaskID: 1, Route: "agent", OnAbsent: "wait", Request: req, ReqHash: hash})
	}

	reg(turnRequest(t, 40, 5000, "FIRST\n"+strings.Repeat("p", 150000)), "h1")
	res, err := a.Claim(ctx, sess)
	if err != nil || res.IsError {
		t.Fatalf("claim: %v %s", err, res.Describe())
	}
	if len(res.Text) > 20000 || strings.Contains(res.Text, "output capped") {
		t.Fatalf("the claim result is %d bytes or was cut by the result cap", len(res.Text))
	}
	for _, want := range []string{"SERVING RULES", "FIRST", "brain_read part=message index=", "NEXT: brain_reply"} {
		if !strings.Contains(res.Text, want) {
			t.Errorf("claim view lacks %q", want)
		}
	}
	lease, ok := fakeagent.ParseLease(res.Text)
	if !ok {
		t.Fatal("no lease in the claim result")
	}

	// ARTEX replaces the pending turn.
	reg(turnRequest(t, 40, 5000, "SECOND"), "h2")
	res, err = a.Reply(ctx, sess, lease, "answer to FIRST", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError || !strings.Contains(res.Text, "turn changed") || !strings.Contains(res.Text, "brain_wait or brain_read") {
		t.Fatalf("a reply to a replaced turn = %s", res.Describe())
	}
	if !hasOutcome(rig.rec, "brain_reply", decDeny, outConflict) {
		t.Error("the refused reply should be recorded as a conflict")
	}
	res, err = a.Wait(ctx, sess, lease, 1)
	if err != nil || res.IsError || !strings.Contains(res.Text, "SECOND") || len(res.Text) > 20000 {
		t.Fatalf("brain_wait should show the new turn: %v %s", err, res.Describe())
	}
	res, err = a.Reply(ctx, sess, lease, "answer to SECOND", nil, 0)
	if err != nil || res.IsError {
		t.Fatalf("the reply to the seen turn should go through: %v %s", err, res.Describe())
	}

	res, err = a.Release(ctx, sess, lease, "upstream")
	if err != nil || res.IsError || !strings.Contains(res.Text, "every later turn") {
		t.Fatalf("release to upstream: %v %s", err, res.Describe())
	}
	res, err = a.Status(ctx)
	if err != nil || !strings.Contains(res.Text, "pinned to upstream (1;") || !strings.Contains(res.Text, sess+" · task 1 · worker") {
		t.Fatalf("brain_status should list the pinned session: %v\n%s", err, res.Text)
	}
}
