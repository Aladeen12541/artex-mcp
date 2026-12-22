package fakeupstream_test

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"artex-mcp/internal/oai"
	"artex-mcp/test/fakeupstream"
)

func do(t *testing.T, fu *fakeupstream.Server, body string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, fu.URL()+"/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer k")
	req.Header.Set("Content-Type", "application/json")
	resp, err := fu.Client().Do(req)
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	return resp
}

func TestStreamingAndRecording(t *testing.T) {
	fu := fakeupstream.New()
	defer fu.Close()
	fu.Push(fakeupstream.Script{Content: "hello", Usage: oai.Usage{PromptTokens: 5, CompletionTokens: 2}})

	resp := do(t, fu, `{"model":"m1","stream":true,"messages":[]}`)
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	body := string(b)
	if !strings.Contains(body, "hello") || !strings.Contains(body, "[DONE]") {
		t.Errorf("streaming body = %q", body)
	}
	if !strings.Contains(body, `"prompt_tokens":5`) {
		t.Errorf("usage chunk missing from stream: %q", body)
	}
	if got := fu.SeenModels(); len(got) != 1 || got[0] != "m1" {
		t.Errorf("SeenModels = %v", got)
	}
	names := strings.Join(fu.SeenHeaderNames(), ",")
	if !strings.Contains(names, "Authorization") {
		t.Errorf("header names = %q", names)
	}
	if fu.Requests() != 1 {
		t.Errorf("requests = %d", fu.Requests())
	}
}

func TestNonStreaming(t *testing.T) {
	fu := fakeupstream.New()
	defer fu.Close()
	fu.Push(fakeupstream.Script{Content: "pong"})
	resp := do(t, fu, `{"model":"m","messages":[]}`)
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.Header.Get("Content-Type") != "application/json" {
		t.Errorf("content-type = %q", resp.Header.Get("Content-Type"))
	}
	if !strings.Contains(string(b), "pong") || strings.Contains(string(b), "data:") {
		t.Errorf("non-streaming body = %q", b)
	}
}

func TestErrorStatus(t *testing.T) {
	fu := fakeupstream.New()
	defer fu.Close()
	fu.Push(fakeupstream.Script{Status: http.StatusTooManyRequests})
	resp := do(t, fu, `{"model":"m","messages":[]}`)
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", resp.StatusCode)
	}
	if !strings.Contains(string(b), "error") {
		t.Errorf("error body = %q", b)
	}
}

func TestDefaultWhenQueueEmpty(t *testing.T) {
	fu := fakeupstream.New()
	defer fu.Close()
	fu.SetDefault(fakeupstream.Script{Content: "def"})
	for i := 0; i < 3; i++ {
		resp := do(t, fu, `{"model":"m","messages":[]}`)
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}
	if fu.Requests() != 3 {
		t.Errorf("requests = %d, want 3", fu.Requests())
	}
}
