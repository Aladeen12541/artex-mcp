package upstream_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"artex-mcp/internal/oai"
	"artex-mcp/internal/upstream"
	"artex-mcp/test/fakeupstream"
)

func newClient(fu *fakeupstream.Server) *upstream.Client {
	return upstream.New(upstream.Options{
		BaseURL:    fu.URL() + "/v1",
		APIKey:     "UPSTREAM-SECRET",
		Model:      "synthetic",
		HTTPClient: fu.Client(),
	})
}

func incoming(body string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer MODEL-PORT-KEY")
	r.Header.Set("X-Artex-Session", "exp12-worker-i41")
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "text/event-stream")
	return r
}

func TestPassthroughStreamingAndHeaders(t *testing.T) {
	fu := fakeupstream.New()
	defer fu.Close()
	fu.Push(fakeupstream.Script{Content: "hi there", Usage: oai.Usage{PromptTokens: 9, CompletionTokens: 3}})
	c := newClient(fu)

	rec := httptest.NewRecorder()
	res, err := c.Passthrough(context.Background(), rec, incoming(`{"model":"agent:claude-code","stream":true,"messages":[]}`),
		[]byte(`{"model":"agent:claude-code","stream":true,"messages":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != 200 {
		t.Errorf("status = %d", res.Status)
	}
	if !res.HaveUsage || res.Usage.PromptTokens != 9 {
		t.Errorf("usage = %+v have=%v", res.Usage, res.HaveUsage)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "hi there") || !strings.Contains(body, "[DONE]") {
		t.Errorf("response body not copied: %q", body)
	}

	// Authorization replaced, X-Artex-Session stripped, model rewritten.
	seen := fu.SeenHeaderNames()
	if !has(seen, "Authorization") {
		t.Error("upstream must receive an Authorization header")
	}
	if has(seen, "X-Artex-Session") {
		t.Error("X-Artex-Session must be stripped before upstream")
	}
	if models := fu.SeenModels(); len(models) != 1 || models[0] != "synthetic" {
		t.Errorf("model should be rewritten to upstream model, got %v", models)
	}
}

func TestPassthroughErrorStatus(t *testing.T) {
	fu := fakeupstream.New()
	defer fu.Close()
	fu.Push(fakeupstream.Script{Status: http.StatusTooManyRequests})
	c := newClient(fu)

	rec := httptest.NewRecorder()
	res, err := c.Passthrough(context.Background(), rec, incoming(`{"model":"agent","messages":[]}`),
		[]byte(`{"model":"agent","messages":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != http.StatusTooManyRequests {
		t.Fatalf("status must pass through verbatim, got %d", res.Status)
	}
	if rec.Code != http.StatusTooManyRequests {
		t.Errorf("recorder code = %d", rec.Code)
	}
}

func TestPassthroughPreservesExtraBodyFields(t *testing.T) {
	fu := fakeupstream.New()
	defer fu.Close()
	fu.SetDefault(fakeupstream.Script{Content: "ok"})
	c := newClient(fu)
	rec := httptest.NewRecorder()
	// Non-streaming with an unknown merged field; only "model" should change.
	body := `{"model":"agent:x","messages":[],"artex_extra":{"k":1}}`
	if _, err := c.Passthrough(context.Background(), rec, incoming(body), []byte(body)); err != nil {
		t.Fatal(err)
	}
	if models := fu.SeenModels(); models[0] != "synthetic" {
		t.Errorf("model = %v, want synthetic", models)
	}
}

func has(ss []string, s string) bool {
	for _, x := range ss {
		if x == s {
			return true
		}
	}
	return false
}

// The upstream receives the exact request bytes with only the model value
// changed (plan §6.6: the request body goes through unchanged).
func TestPassthroughForwardsBodyBytes(t *testing.T) {
	var got []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
	}))
	defer srv.Close()
	c := upstream.New(upstream.Options{BaseURL: srv.URL + "/v1", APIKey: "K", Model: "deepseek-chat", HTTPClient: srv.Client()})
	in := "{ \"model\":\"agent:x\",\n \"n\": 18446744073709551616, \"s\":\"\u00fc\U0001F600<&>\", \"extra_body\":{\"thinking\":{\"type\":\"enabled\"}} }"
	want := "{ \"model\":\"deepseek-chat\",\n \"n\": 18446744073709551616, \"s\":\"\u00fc\U0001F600<&>\", \"extra_body\":{\"thinking\":{\"type\":\"enabled\"}} }"
	rec := httptest.NewRecorder()
	if _, err := c.Passthrough(context.Background(), rec, incoming(in), []byte(in)); err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Fatalf("upstream body:\n got %q\nwant %q", got, want)
	}
}
