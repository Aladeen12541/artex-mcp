package norma

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Autumn-27/norma/llm"

	"artex-mcp/internal/broker"
	"artex-mcp/internal/modelport"
	"artex-mcp/test/fakes"
)

// ARTEX's own client must see a dead or interrupted provider as an error, as
// it does when it calls the provider itself: only then does ARTEX retry or
// fail over. It used to take an empty or half answer for a complete one.
func TestN13_ProviderFailureIsAnError(t *testing.T) {
	for _, tc := range []struct {
		name string
		h    http.HandlerFunc // nil: nothing listens
	}{
		{name: "unreachable"},
		{name: "cut", h: func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"I verified the bug and \"}}]}\n\n")
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider := httptest.NewServer(tc.h)
			defer provider.Close()
			if tc.h == nil {
				provider.Close()
			}
			acc := fakes.NewAccess()
			b := broker.New(acc, fakes.NewResolver(), fakes.NewRouteStore(), fakes.NewRecorder(), broker.Options{})
			t.Cleanup(b.Close)
			s := modelport.New(b, fakes.NewResolver(), acc, fakes.NewRecorder(), modelport.Options{ModelPortKey: modelPortKey,
				Upstream: modelport.UpstreamConfig{BaseURL: provider.URL + "/v1", APIKey: "UP", Model: "m"}})
			ts := httptest.NewServer(s.Routes())
			t.Cleanup(ts.Close)

			req := llm.CompletionRequest{System: []string{"s"}, Messages: []llm.Message{llm.UserText("q")}, MaxTokens: 100}
			for name, srv := range map[string]*httptest.Server{"direct": provider, "through artex-mcp": ts} {
				h := &harness{t: t, ts: srv}
				msg, stop, _, err := drain(context.Background(), h.provider(t, workerSess, "upstream"), req)
				if err == nil {
					t.Errorf("%s: the client took %q (stop %q) for a complete answer", name, msg.Text(), stop)
				}
			}
		})
	}
}
