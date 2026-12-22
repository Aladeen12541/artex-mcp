package oai

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestDecodeRequestLenient(t *testing.T) {
	body := []byte(`{
		"model":"agent:claude-code",
		"messages":[{"role":"system","content":"sys"},{"role":"user","content":"hi"}],
		"tools":[{"type":"function","function":{"name":"Bash","description":"run","parameters":{"type":"object"}}}],
		"stream":true,
		"temperature":0.2,
		"artex_custom_field":{"x":1}
	}`)
	r, err := DecodeRequest(body)
	if err != nil {
		t.Fatal(err)
	}
	if r.Model != "agent:claude-code" {
		t.Errorf("model = %q", r.Model)
	}
	if len(r.Messages) != 2 || r.Messages[0].Role != "system" {
		t.Fatalf("messages = %+v", r.Messages)
	}
	if !r.Stream {
		t.Error("stream should be true")
	}
	if len(r.Tools) != 1 || r.Tools[0].Function.Name != "Bash" {
		t.Errorf("tools = %+v", r.Tools)
	}
	if !bytes.Equal(r.Raw(), body) {
		t.Error("Raw() must equal the input bytes")
	}
}

func TestContentText(t *testing.T) {
	str := Message{Content: json.RawMessage(`"plain text"`)}
	if got := str.ContentText(); got != "plain text" {
		t.Errorf("string content = %q", got)
	}
	arr := Message{Content: json.RawMessage(`[{"type":"text","text":"a"},{"type":"text","text":"b"}]`)}
	if got := arr.ContentText(); got != "ab" {
		t.Errorf("array content = %q", got)
	}
	empty := Message{}
	if got := empty.ContentText(); got != "" {
		t.Errorf("empty content = %q", got)
	}
}

func TestEstimateTokens(t *testing.T) {
	cases := map[int]int{0: 0, 1: 1, 7: 2, 35: 10, 350: 100}
	for in, want := range cases {
		if got := EstimateTokens(in); got != want {
			t.Errorf("EstimateTokens(%d) = %d, want %d", in, got, want)
		}
	}
}

// parseFrames splits an SSE body into its data: payloads (excluding comments and
// [DONE]).
func parseFrames(t *testing.T, body string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimRight(line, "\r")
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		d := strings.TrimSpace(line[len("data:"):])
		if d == "" || d == "[DONE]" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(d), &m); err != nil {
			t.Fatalf("frame not JSON: %q: %v", d, err)
		}
		out = append(out, m)
	}
	return out
}

func TestStreamWriterOrder(t *testing.T) {
	var buf bytes.Buffer
	sw := NewStreamWriter(&buf, "agent")
	if err := sw.Reasoning("thinking"); err != nil {
		t.Fatal(err)
	}
	if err := sw.Content("hello"); err != nil {
		t.Fatal(err)
	}
	if err := sw.ToolCall(0, "call_a", "Bash", `{"cmd":"ls"}`); err != nil {
		t.Fatal(err)
	}
	if err := sw.ToolCall(1, "call_b", "Read", `{"path":"/x"}`); err != nil {
		t.Fatal(err)
	}
	if err := sw.Finish("tool_calls"); err != nil {
		t.Fatal(err)
	}
	if err := sw.UsageChunk(Usage{PromptTokens: 5, CompletionTokens: 7}); err != nil {
		t.Fatal(err)
	}
	if err := sw.Done(); err != nil {
		t.Fatal(err)
	}
	body := buf.String()
	if !strings.HasSuffix(strings.TrimSpace(body), "data: [DONE]") {
		t.Error("stream must end with data: [DONE]")
	}
	frames := parseFrames(t, body)
	// reasoning, content, tool0, tool1, finish, usage
	if len(frames) != 6 {
		t.Fatalf("want 6 frames, got %d", len(frames))
	}
	// role only on the first delta
	d0 := frames[0]["choices"].([]any)[0].(map[string]any)["delta"].(map[string]any)
	if d0["role"] != "assistant" {
		t.Error("first delta should carry role assistant")
	}
	if d0["reasoning_content"] != "thinking" {
		t.Errorf("first frame reasoning = %v", d0["reasoning_content"])
	}
	// tool call frames carry distinct indices and whole arguments
	tc0 := frames[2]["choices"].([]any)[0].(map[string]any)["delta"].(map[string]any)["tool_calls"].([]any)[0].(map[string]any)
	if tc0["index"].(float64) != 0 || tc0["id"] != "call_a" {
		t.Errorf("tool call 0 = %+v", tc0)
	}
	if tc0["function"].(map[string]any)["arguments"] != `{"cmd":"ls"}` {
		t.Errorf("tool call 0 args = %v", tc0["function"])
	}
	tc1 := frames[3]["choices"].([]any)[0].(map[string]any)["delta"].(map[string]any)["tool_calls"].([]any)[0].(map[string]any)
	if tc1["index"].(float64) != 1 {
		t.Errorf("tool call 1 index = %v", tc1["index"])
	}
	// finish frame
	if frames[4]["choices"].([]any)[0].(map[string]any)["finish_reason"] != "tool_calls" {
		t.Error("finish frame missing finish_reason")
	}
	// usage frame: empty choices, usage set
	if len(frames[5]["choices"].([]any)) != 0 {
		t.Error("usage frame must have empty choices")
	}
	if frames[5]["usage"].(map[string]any)["prompt_tokens"].(float64) != 5 {
		t.Error("usage frame prompt_tokens")
	}
}

func TestWriteCompletionAndParseUsage(t *testing.T) {
	var buf bytes.Buffer
	err := WriteCompletion(&buf, "agent", "hi", "why", []ReplyToolCall{{ID: "call_a", Name: "Bash", Arguments: "{}"}}, "tool_calls",
		Usage{PromptTokens: 3, CompletionTokens: 4})
	if err != nil {
		t.Fatal(err)
	}
	var resp map[string]any
	if err := json.Unmarshal(buf.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp["object"] != "chat.completion" {
		t.Errorf("object = %v", resp["object"])
	}
	ch := resp["choices"].([]any)[0].(map[string]any)
	if ch["finish_reason"] != "tool_calls" {
		t.Errorf("finish = %v", ch["finish_reason"])
	}
	u, ok := ParseUsage(buf.Bytes())
	if !ok || u.PromptTokens != 3 || u.CompletionTokens != 4 {
		t.Errorf("ParseUsage = %+v ok=%v", u, ok)
	}
}

func TestCopyUsageFromSSE(t *testing.T) {
	src := "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n" +
		": keep-alive\n\n" +
		"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":11,\"completion_tokens\":22}}\n\n" +
		"data: [DONE]\n\n"
	var dst bytes.Buffer
	u, ok, err := CopyUsageFromSSE(&dst, nil, strings.NewReader(src))
	if err != nil {
		t.Fatal(err)
	}
	if dst.String() != src {
		t.Error("CopyUsageFromSSE must copy the body verbatim")
	}
	if !ok || u.PromptTokens != 11 || u.CompletionTokens != 22 {
		t.Errorf("usage = %+v ok=%v", u, ok)
	}
}
