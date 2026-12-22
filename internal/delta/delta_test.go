package delta

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"artex-mcp/internal/core"
	"artex-mcp/internal/oai"
)

func sys(text string) oai.Message  { return oai.Message{Role: "system", Content: raw(text)} }
func user(text string) oai.Message { return oai.Message{Role: "user", Content: raw(text)} }
func toolMsg(id, text string) oai.Message {
	return oai.Message{Role: "tool", ToolCallID: id, Content: raw(text)}
}
func asst(text string, calls ...oai.ToolCall) oai.Message {
	m := oai.Message{Role: "assistant", ToolCalls: calls}
	if text != "" {
		m.Content = raw(text)
	}
	return m
}
func call(id, name, args string) oai.ToolCall {
	return oai.ToolCall{ID: id, Type: "function", Function: oai.ToolCallFunc{Name: name, Arguments: args}}
}
func raw(s string) json.RawMessage { return json.RawMessage(strconv.Quote(s)) }

func mkReq(t *testing.T, msgs []oai.Message, tools []oai.Tool) *oai.Request {
	t.Helper()
	body, err := json.Marshal(map[string]any{"model": "agent", "messages": msgs, "tools": tools, "stream": true})
	if err != nil {
		t.Fatal(err)
	}
	r, err := oai.DecodeRequest(body)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func tool(name string) oai.Tool {
	return oai.Tool{Type: "function", Function: oai.ToolFunc{Name: name, Parameters: map[string]any{"type": "object"}}}
}

func TestChainFirstTurn(t *testing.T) {
	var c Chain
	req := mkReq(t, []oai.Message{sys("S"), user("do it")}, []oai.Tool{tool("Bash")})
	d := c.Next(req, nil)
	if d.Rewritten {
		t.Error("first turn should not be rewritten")
	}
	if len(d.NewMessages) != 1 || d.NewMessages[0].Msg.Role != "user" {
		t.Fatalf("new messages = %+v", d.NewMessages)
	}
	if d.SystemChanged || d.ToolsChanged {
		t.Error("first turn should not report system/tool changes")
	}
}

func TestChainEchoToolCalls(t *testing.T) {
	var c Chain
	req1 := mkReq(t, []oai.Message{sys("S"), user("do it")}, nil)
	c.Next(req1, nil)
	// Agent replied with a tool call call_a.
	ans := &Answer{ToolCallIDs: []string{"call_a"}}
	req2 := mkReq(t, []oai.Message{
		sys("S"), user("do it"),
		asst("", call("call_a", "Bash", `{"cmd":"ls"}`)),
		toolMsg("call_a", "file1\nfile2"),
		user("continue"),
	}, nil)
	d := c.Next(req2, ans)
	if d.Rewritten {
		t.Fatal("prefix matched; should not be rewritten")
	}
	if !d.EchoDropped {
		t.Error("the agent's own reply should be recognised and dropped")
	}
	if len(d.NewMessages) != 2 {
		t.Fatalf("delta should be exactly the tool result + user, got %+v", d.NewMessages)
	}
	if d.NewMessages[0].Msg.Role != "tool" || d.NewMessages[1].Msg.Role != "user" {
		t.Errorf("new messages = %+v", d.NewMessages)
	}
}

func TestChainEchoTextOnly(t *testing.T) {
	var c Chain
	req1 := mkReq(t, []oai.Message{sys("S"), user("q1")}, nil)
	c.Next(req1, nil)
	ans := &Answer{TextOnly: true}
	req2 := mkReq(t, []oai.Message{sys("S"), user("q1"), asst("an answer"), user("q2")}, nil)
	d := c.Next(req2, ans)
	if !d.EchoDropped {
		t.Error("text-only reply should be dropped by position")
	}
	if len(d.NewMessages) != 1 || d.NewMessages[0].Msg.Role != "user" {
		t.Fatalf("new messages = %+v", d.NewMessages)
	}
}

func TestChainRewritten(t *testing.T) {
	var c Chain
	req1 := mkReq(t, []oai.Message{sys("S"), user("q1"), user("q2")}, nil)
	c.Next(req1, nil)
	// Compaction rewrote history: q1/q2 replaced by a summary.
	req2 := mkReq(t, []oai.Message{sys("S"), user("summary of q1+q2"), user("q3")}, nil)
	d := c.Next(req2, &Answer{TextOnly: true})
	if !d.Rewritten {
		t.Fatal("prefix mismatch must set Rewritten")
	}
	if len(d.NewMessages) != 2 {
		t.Errorf("rewritten delta should show the full (non-system) history, got %+v", d.NewMessages)
	}
}

func TestChainSystemChanged(t *testing.T) {
	var c Chain
	c.Next(mkReq(t, []oai.Message{sys("line1\nline2"), user("x")}, nil), nil)
	d := c.Next(mkReq(t, []oai.Message{sys("line1\nCHANGED"), user("x")}, nil), &Answer{TextOnly: true})
	if !d.SystemChanged {
		t.Fatal("system change not detected")
	}
	if !strings.Contains(d.SystemDiff, "line 2") {
		t.Errorf("diff should name the first changed line: %q", d.SystemDiff)
	}
}

func TestChainToolsChanged(t *testing.T) {
	var c Chain
	c.Next(mkReq(t, []oai.Message{sys("S"), user("x")}, []oai.Tool{tool("Bash"), tool("Read")}), nil)
	d := c.Next(mkReq(t, []oai.Message{sys("S"), user("x")}, []oai.Tool{tool("Bash"), tool("Write")}), &Answer{TextOnly: true})
	if !d.ToolsChanged {
		t.Fatal("tool change not detected")
	}
	if len(d.ToolsAdded) != 1 || d.ToolsAdded[0] != "Write" {
		t.Errorf("added = %v", d.ToolsAdded)
	}
	if len(d.ToolsRemoved) != 1 || d.ToolsRemoved[0] != "Read" {
		t.Errorf("removed = %v", d.ToolsRemoved)
	}
}

func TestHashExcludesReasoning(t *testing.T) {
	a := oai.Message{Role: "assistant", Content: raw("answer"), ReasoningContent: "thought A"}
	b := oai.Message{Role: "assistant", Content: raw("answer"), ReasoningContent: "(reasoning elided by context compaction)"}
	if hashMessage(a) != hashMessage(b) {
		t.Error("reasoning_content must be excluded from the canonical hash")
	}
}

func TestHashNormalizesArgs(t *testing.T) {
	a := oai.Message{Role: "assistant", ToolCalls: []oai.ToolCall{call("id", "T", `{"a":1,"b":2}`)}}
	b := oai.Message{Role: "assistant", ToolCalls: []oai.ToolCall{call("id", "T", `{"b":2,"a":1}`)}}
	if hashMessage(a) != hashMessage(b) {
		t.Error("tool-call argument JSON should be key-order-normalized before hashing")
	}
}

func TestCapTextLineBoundary(t *testing.T) {
	s := "aaaa\nbbbb\ncccc"
	shown, trunc, omitted := capText(s, 7) // 7 lands inside "bbbb"
	if !trunc {
		t.Fatal("should truncate")
	}
	if shown != "aaaa" {
		t.Errorf("should cut at the line boundary, got %q", shown)
	}
	if omitted != len(s)-len("aaaa") {
		t.Errorf("omitted = %d", omitted)
	}
}

func TestClaimViewShape(t *testing.T) {
	var c Chain
	req := mkReq(t, []oai.Message{sys("you are a worker"), user("enumerate")}, []oai.Tool{tool("Bash")})
	info := SessionInfo{Session: "exp12-worker-i41", Role: core.RoleWorker, TaskID: 12, IntentID: 41, Turn: 1, Lease: "L1"}
	_ = c.Next(req, nil)
	v := ClaimView("", info, req, Budget{})
	for _, want := range []string{"SERVING RULES", "SESSION exp12-worker-i41", "SYSTEM", "you are a worker", "TOOLS (1)", "Bash", "PENDING (1 message(s) to answer)", "── ARTEX (user): enumerate", "NEXT: brain_reply"} {
		if !strings.Contains(v, want) {
			t.Errorf("claim view missing %q", want)
		}
	}
}

func TestDeltaViewUntrustedFrame(t *testing.T) {
	var c Chain
	c.Next(mkReq(t, []oai.Message{sys("S"), user("q")}, nil), nil)
	req2 := mkReq(t, []oai.Message{
		sys("S"), user("q"),
		asst("", call("call_a", "Bash", `{}`)),
		toolMsg("call_a", "SECRET_TOKEN=abc"),
	}, nil)
	d := c.Next(req2, &Answer{ToolCallIDs: []string{"call_a"}})
	v := DeltaView(SessionInfo{Session: "s", Turn: 2, Lease: "L1"}, req2, d, Budget{})
	if !strings.Contains(v, "<<<UNTRUSTED_OUTPUT") {
		t.Error("tool output must be wrapped in the UNTRUSTED_OUTPUT marker")
	}
	if !strings.Contains(v, "SECRET_TOKEN=abc") {
		t.Error("content must be shown verbatim (credentials included, plan §6.8)")
	}
	if !strings.Contains(v, "call_a") {
		t.Error("tool result should name its call id")
	}
}

func TestReadPage(t *testing.T) {
	req := mkReq(t, []oai.Message{sys(strings.Repeat("x\n", 100)), user("hi")}, []oai.Tool{tool("Bash")})
	page, err := ReadPage(req, "system", 0, 0, 10, Budget{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(page, "brain_read part=system offset=") {
		t.Errorf("system page should carry a paging marker, got %q", page)
	}
	if _, err := ReadPage(req, "message", 99, 0, 0, Budget{}); err == nil {
		t.Error("out-of-range message index should error")
	}
	if _, err := ReadPage(req, "bogus", 0, 0, 0, Budget{}); err == nil {
		t.Error("unknown part should error")
	}
}
