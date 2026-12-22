// Package fakeupstream is a scripted, OpenAI-compatible upstream provider for
// tests. It answers /chat/completions in streaming or non-streaming form, can
// return error statuses (429/5xx), and records the header NAMES it saw and the
// model it received — never request bodies, which stay in memory only.
package fakeupstream

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"sync"

	"artex-mcp/internal/oai"
)

// Script is one programmed response. A non-zero Status other than 200 returns an
// error body with that status. Otherwise the reply is streamed when the request
// asked for streaming, else returned as a single JSON completion.
type Script struct {
	Status    int
	Reasoning string
	Content   string
	ToolCalls []ToolCall
	Usage     oai.Usage
}

// ToolCall is a scripted tool call.
type ToolCall struct {
	ID        string
	Name      string
	Arguments string
}

// Server is a scripted upstream. The zero value is not usable; call New.
type Server struct {
	ts *httptest.Server

	mu          sync.Mutex
	scripts     []Script
	def         Script
	hasDef      bool
	seenHeaders []string
	seenModels  []string
	requests    int
}

// New starts a scripted upstream server. Call Close when done.
func New() *Server {
	s := &Server{}
	s.ts = httptest.NewServer(http.HandlerFunc(s.handle))
	return s
}

// URL is the server base (without /chat/completions).
func (s *Server) URL() string { return s.ts.URL }

// Client is the server's http client.
func (s *Server) Client() *http.Client { return s.ts.Client() }

// Close shuts the server down.
func (s *Server) Close() { s.ts.Close() }

// Push enqueues a scripted response, consumed once (FIFO).
func (s *Server) Push(script Script) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.scripts = append(s.scripts, script)
}

// SetDefault sets the response used when the queue is empty.
func (s *Server) SetDefault(script Script) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.def = script
	s.hasDef = true
}

// Requests returns how many requests the server has answered.
func (s *Server) Requests() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requests
}

// SeenHeaderNames returns the sorted, de-duplicated header names seen across all
// requests (useful to assert Authorization present and X-Artex-Session absent).
func (s *Server) SeenHeaderNames() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.seenHeaders...)
}

// SeenModels returns the model field of each request body, in order.
func (s *Server) SeenModels() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.seenModels...)
}

func (s *Server) handle(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(io.LimitReader(r.Body, 64<<20))
	var probe struct {
		Model  string `json:"model"`
		Stream bool   `json:"stream"`
	}
	_ = json.Unmarshal(body, &probe)

	s.mu.Lock()
	s.requests++
	s.recordHeadersLocked(r.Header)
	s.seenModels = append(s.seenModels, probe.Model)
	script, ok := s.nextScriptLocked()
	s.mu.Unlock()
	if !ok {
		script = Script{Content: "ok", Usage: oai.Usage{PromptTokens: 1, CompletionTokens: 1}}
	}

	if script.Status != 0 && script.Status != http.StatusOK {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(script.Status)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error": map[string]any{"message": "fakeupstream error", "type": "upstream_error"},
		})
		return
	}

	if probe.Stream {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)
		sw := oai.NewStreamWriter(w, probe.Model)
		if script.Reasoning != "" {
			_ = sw.Reasoning(script.Reasoning)
		}
		if script.Content != "" {
			_ = sw.Content(script.Content)
		}
		for i, c := range script.ToolCalls {
			_ = sw.ToolCall(i, c.ID, c.Name, c.Arguments)
		}
		finish := "stop"
		if len(script.ToolCalls) > 0 {
			finish = "tool_calls"
		}
		_ = sw.Finish(finish)
		_ = sw.UsageChunk(script.Usage)
		_ = sw.Done()
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	calls := make([]oai.ReplyToolCall, len(script.ToolCalls))
	for i, c := range script.ToolCalls {
		calls[i] = oai.ReplyToolCall{ID: c.ID, Name: c.Name, Arguments: c.Arguments}
	}
	finish := "stop"
	if len(script.ToolCalls) > 0 {
		finish = "tool_calls"
	}
	_ = oai.WriteCompletion(w, probe.Model, script.Content, script.Reasoning, calls, finish, script.Usage)
}

func (s *Server) nextScriptLocked() (Script, bool) {
	if len(s.scripts) > 0 {
		sc := s.scripts[0]
		s.scripts = s.scripts[1:]
		return sc, true
	}
	if s.hasDef {
		return s.def, true
	}
	return Script{}, false
}

func (s *Server) recordHeadersLocked(h http.Header) {
	set := make(map[string]bool, len(s.seenHeaders))
	for _, n := range s.seenHeaders {
		set[n] = true
	}
	for name := range h {
		if !set[name] {
			set[name] = true
			s.seenHeaders = append(s.seenHeaders, name)
		}
	}
	sort.Strings(s.seenHeaders)
}
