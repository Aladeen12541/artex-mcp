package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"artex-mcp/test/labscript"
)

func TestHandler(t *testing.T) {
	srv := httptest.NewServer(handler("lab says hi", nil))
	defer srv.Close()
	post := func(body string) (int, string, string) {
		resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, resp.Header.Get("Content-Type"), string(b)
	}

	code, ctype, body := post(`{"model":"deepseek-chat","messages":[{"role":"user","content":"x"}]}`)
	if code != 200 || ctype != "application/json" || !strings.Contains(body, `"lab says hi"`) || !strings.Contains(body, `"deepseek-chat"`) {
		t.Errorf("completion: %d %s %s", code, ctype, body)
	}
	code, ctype, body = post(`{"model":"m","stream":true,"messages":[]}`)
	if code != 200 || ctype != "text/event-stream" || !strings.Contains(body, "lab says hi") || !strings.HasSuffix(strings.TrimSpace(body), "data: [DONE]") {
		t.Errorf("stream: %d %s %s", code, ctype, body)
	}
	if code, _, _ = post(`not json`); code != 400 {
		t.Errorf("bad body: %d", code)
	}

	resp, err := http.Get(srv.URL + "/v1/models")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(b), `"lab-upstream"`) {
		t.Errorf("models: %d %s", resp.StatusCode, b)
	}
}

// TestScripted checks that with a script the worker's tool set gets the
// script's tool call, streamed and not, and anything else the fixed reply.
func TestScripted(t *testing.T) {
	script := &labscript.Script{Target: "http://10.231.0.10:8080/", Evidence: "marker-"}
	srv := httptest.NewServer(handler("plain", script))
	defer srv.Close()
	worker := `"tools":[{"type":"function","function":{"name":"Bash"}},{"type":"function","function":{"name":"record_fact"}}],` +
		`"messages":[{"role":"system","content":"Intent id: 4"},{"role":"user","content":"Start executing the intent"}]`
	post := func(body string) string {
		resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != 200 {
			t.Fatalf("status %d: %s", resp.StatusCode, b)
		}
		return string(b)
	}

	var c struct {
		Choices []struct {
			Message struct {
				Content   string `json:"content"`
				ToolCalls []struct {
					ID       string `json:"id"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
	}
	if err := json.Unmarshal([]byte(post(`{"model":"m",`+worker+`}`)), &c); err != nil {
		t.Fatal(err)
	}
	m := c.Choices[0].Message
	if c.Choices[0].FinishReason != "tool_calls" || len(m.ToolCalls) != 1 || m.ToolCalls[0].Function.Name != "Bash" ||
		!strings.HasPrefix(m.ToolCalls[0].ID, "call_") || !strings.Contains(m.ToolCalls[0].Function.Arguments, "curl -sS -m 20 http://10.231.0.10:8080/") {
		t.Fatalf("worker turn: %+v", c)
	}

	stream := post(`{"model":"m","stream":true,` + worker + `}`)
	if !strings.Contains(stream, `"tool_calls"`) || !strings.Contains(stream, `\"command\"`) || !strings.HasSuffix(strings.TrimSpace(stream), "data: [DONE]") {
		t.Fatalf("streamed worker turn: %s", stream)
	}

	if plain := post(`{"model":"m","messages":[{"role":"user","content":"summarise"}]}`); !strings.Contains(plain, `"plain"`) {
		t.Fatalf("compactor-like turn: %s", plain)
	}
}
