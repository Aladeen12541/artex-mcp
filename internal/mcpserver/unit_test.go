package mcpserver

import (
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/auth"

	"artex-mcp/internal/config"
	"artex-mcp/internal/core"
	"artex-mcp/test/fakes"
)

func TestInstructionsWithinLimit(t *testing.T) {
	if n := len(Instructions); n == 0 || n > 4096 {
		t.Fatalf("instructions length = %d, want 1..4096", n)
	}
	for _, want := range []string{"brain_", "artex_task_create", "SERVING RULES", "drive"} {
		if !strings.Contains(Instructions, want) {
			t.Errorf("instructions missing %q", want)
		}
	}
}

func TestCapTruncatesAtLimit(t *testing.T) {
	s := &Server{cfg: &config.Config{Brain: config.Brain{ViewChars: 50}}}
	short := "a\nb\nc"
	if got := s.cap(short); got != short {
		t.Fatalf("short text must pass through unchanged, got %q", got)
	}
	long := strings.Repeat("line\n", 100)
	got := s.cap(long)
	if !strings.Contains(got, "output capped at 50 characters") {
		t.Fatalf("expected a cap marker, got %q", got)
	}
}

// middlewareChain builds the exact Origin → pre-check → bearer wrapping that
// Handler uses, around a handler that writes 200.
func (s *Server) middlewareChain() http.Handler {
	final := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	var h http.Handler = final
	h = auth.RequireBearerToken(s.verifyToken, &auth.RequireBearerTokenOptions{AllowMissingExpiration: true})(h)
	h = s.bearerPreCheck(h)
	h = s.originGuard(h)
	return h
}

func TestOneLineCutsBetweenCharacters(t *testing.T) {
	s := "aé€😀" // 1, 2, 3 and 4 bytes
	for limit, want := range map[int]string{0: "…", 1: "a…", 2: "a…", 3: "aé…", 5: "aé…", 6: "aé€…", 9: "aé€…", 10: s} {
		if got := oneLine(s, limit); got != want {
			t.Errorf("oneLine(%d) = %q, want %q", limit, got, want)
		}
	}
	if got := oneLine("a\nb\rc", 10); got != "a b c" {
		t.Errorf("line breaks: %q", got)
	}
}

func TestMiddleware(t *testing.T) {
	cfg := config.Default()
	cfg.MCP.AllowedOrigins = []string{"https://ok.example"}
	access := fakes.NewAccess()
	access.AddPrincipal(core.Principal{ID: "p1", Label: "codex"}, "good-token")
	s := &Server{cfg: cfg, deps: Deps{Access: access}}
	h := s.middlewareChain()

	cases := []struct {
		name   string
		auth   string
		origin string
		want   int
	}{
		{"missing token", "", "", http.StatusBadRequest},
		{"malformed token with space", "Bearer ab cd", "", http.StatusBadRequest},
		{"not bearer scheme", "Basic Zm9v", "", http.StatusBadRequest},
		{"unknown token", "Bearer nope", "", http.StatusBadRequest},
		{"foreign origin", "Bearer good-token", "https://evil.example", http.StatusForbidden},
		{"allowed origin + good token", "Bearer good-token", "https://ok.example", http.StatusOK},
		{"no origin + good token", "Bearer good-token", "", http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader("{}"))
			if tc.auth != "" {
				req.Header.Set("Authorization", tc.auth)
			}
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d (body %q)", rec.Code, tc.want, rec.Body.String())
			}
		})
	}
}

func TestLowestProfile(t *testing.T) {
	models := map[int64]string{1: "agent:codex", 3: "deepseek-chat", 5: core.RouteAgent, 9: core.RouteUpstream, 7: core.RouteUpstream}
	for id := int64(10); id < 60; id++ { // many duplicates, so a first-match pick shows
		models[id] = core.RouteUpstream
	}
	cases := []struct {
		model string
		want  int64
		ok    bool
	}{
		{core.RouteUpstream, 7, true},
		{"agent:codex", 1, true},
		{"agent:hermes", 0, false},
		{"agent:code", 0, false}, // exact match only
	}
	for _, tc := range cases {
		if got, ok := lowestProfile(models, tc.model); got != tc.want || ok != tc.ok {
			t.Errorf("lowestProfile(%q) = %d, %t; want %d, %t", tc.model, got, ok, tc.want, tc.ok)
		}
	}
}

// TestArtexTaskCreateSchemaMatchesInput keeps the written-out schema in step
// with artexTaskCreateIn: the same properties, the fields without omitempty
// required, no other properties allowed, and brain's enum equal to brainModes.
func TestArtexTaskCreateSchemaMatchesInput(t *testing.T) {
	var schema struct {
		Type       string `json:"type"`
		Properties map[string]struct {
			Enum []string `json:"enum"`
		} `json:"properties"`
		Required             []string `json:"required"`
		AdditionalProperties *bool    `json:"additionalProperties"`
	}
	if err := json.Unmarshal(artexTaskCreateSchema, &schema); err != nil {
		t.Fatal(err)
	}
	var fields, required []string
	rt := reflect.TypeFor[artexTaskCreateIn]()
	for i := range rt.NumField() {
		name, opts, _ := strings.Cut(rt.Field(i).Tag.Get("json"), ",")
		fields = append(fields, name)
		if !strings.Contains(opts, "omitempty") {
			required = append(required, name)
		}
	}
	slices.Sort(fields)
	if got := slices.Sorted(maps.Keys(schema.Properties)); !slices.Equal(got, fields) {
		t.Errorf("schema properties %v, struct fields %v", got, fields)
	}
	if !slices.Equal(schema.Required, required) {
		t.Errorf("schema required %v, want %v", schema.Required, required)
	}
	if schema.Type != "object" || schema.AdditionalProperties == nil || *schema.AdditionalProperties {
		t.Errorf("schema must be an object without additional properties")
	}
	if got := schema.Properties["brain"].Enum; !slices.Equal(got, brainModes) {
		t.Errorf("brain enum %v, want %v", got, brainModes)
	}
}

func TestVerifyTokenWrapsUnknownAsOAuth(t *testing.T) {
	access := fakes.NewAccess()
	access.AddPrincipal(core.Principal{ID: "p1"}, "good")
	s := &Server{deps: Deps{Access: access}}
	if _, err := s.verifyToken(t.Context(), "nope", nil); err == nil {
		t.Fatal("unknown token must error")
	} else if !strings.Contains(err.Error(), "unknown token") {
		t.Fatalf("err = %v", err)
	}
	ti, err := s.verifyToken(t.Context(), "good", nil)
	if err != nil || ti == nil || ti.UserID != "p1" {
		t.Fatalf("good token: ti=%v err=%v", ti, err)
	}
}
