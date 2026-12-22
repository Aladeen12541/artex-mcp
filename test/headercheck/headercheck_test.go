package headercheck

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/llmpolicy"
	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/transcript"

	"artex-mcp/internal/core"
	"artex-mcp/internal/session"
)

const (
	headerKey   = "X-Artex-Session"
	modelKey    = "headercheck-synthetic-key" // stands in for the model-port key
	agentModel  = "agent:headercheck"
	exploration = int64(4242)
	intentID    = int64(77)
	mainSeg     = 3
	btwID       = "q9"
)

// hit is all the test server keeps of a request: no message content.
type hit struct {
	path    string
	present bool   // the session header was sent
	session string // its value
	bearer  bool   // Authorization carried the profile's key
	model   string
	stream  bool
}

type recorder struct {
	mu   sync.Mutex
	hits []hit
}

func (r *recorder) take() []hit {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.hits
	r.hits = nil
	return out
}

// newServer is an OpenAI-compatible endpoint that answers every chat
// completion with "OK", streamed when the request asks for it.
func newServer(t *testing.T) (*httptest.Server, *recorder) {
	t.Helper()
	rec := &recorder{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model  string `json:"model"`
			Stream bool   `json:"stream"`
		}
		_ = json.NewDecoder(io.LimitReader(r.Body, 8<<20)).Decode(&body)
		vals, present := r.Header[http.CanonicalHeaderKey(headerKey)]
		h := hit{path: r.URL.Path, present: present, bearer: r.Header.Get("Authorization") == "Bearer "+modelKey,
			model: body.Model, stream: body.Stream}
		if present {
			h.session = vals[0]
		}
		rec.mu.Lock()
		rec.hits = append(rec.hits, h)
		rec.mu.Unlock()

		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/chat/completions") {
			http.NotFound(w, r)
			return
		}
		const usage = `"usage":{"prompt_tokens":5,"completion_tokens":1,"total_tokens":6}`
		if !body.Stream {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"id":"hc","object":"chat.completion","created":0,"model":%q,`+
				`"choices":[{"index":0,"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}],%s}`, body.Model, usage)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, frame := range []string{
			`{"id":"hc","object":"chat.completion.chunk","created":0,"choices":[{"index":0,"delta":{"role":"assistant","content":"OK"},"finish_reason":null}]}`,
			`{"id":"hc","object":"chat.completion.chunk","created":0,"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
			`{"id":"hc","object":"chat.completion.chunk","created":0,"choices":[],` + usage + `}`,
			`[DONE]`,
		} {
			fmt.Fprintf(w, "data: %s\n\n", frame)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, rec
}

// setupOptions are the affinity options ARTEX stores for a profile that
// artex-mcp setup creates: session_header_key X-Artex-Session with
// session_header_mode custom, session recovery and prompt-cache keys off
// (internal/artexapi/setup.go CreateProfile; ARTEX server/llm_affinity.go
// resolveAffinityInput, llmpolicy.Options.Normalize).
func setupOptions(t *testing.T) llmpolicy.Options {
	t.Helper()
	o, err := llmpolicy.Options{
		SessionHeaderMode:   llmpolicy.Custom,
		SessionRecoveryMode: llmpolicy.Off,
		PromptCacheKeyMode:  llmpolicy.Off,
	}.Normalize(headerKey)
	if err != nil {
		t.Fatalf("normalize the setup profile's options: %v", err)
	}
	return o
}

// profileConfig is the agent.Config ARTEX's server builds from a stored
// profile (server/server.go configFromProfile): agent.ConfigFrom with the
// profile's format, model, base URL and key, then its streaming flag, session
// header key and affinity options.
func profileConfig(baseURL string, streaming bool, opts llmpolicy.Options) agent.Config {
	cfg := agent.ConfigFrom("openai", agentModel, baseURL+"/v1", modelKey, "")
	cfg.Stream = streaming
	cfg.SessionHeaderKey = headerKey
	cfg.Options = opts
	return cfg
}

// roleCase is one ARTEX session: the id as ARTEX builds it, where it builds
// it, and what artex-mcp must read from it.
type roleCase struct {
	name    string
	sid     string
	source  string // ARTEX file that builds the id
	literal string // the format literal it uses there
	want    session.ID
}

func roleCases() []roleCase {
	e := exploration
	return []roleCase{
		{"goals", fmt.Sprintf("exp%d-goals", e), "agent/goals.go", `"exp%d-goals"`,
			session.ID{Role: core.RoleGoals, ExplorationID: e}},
		{"planner", fmt.Sprintf("exp%d-planner", e), "agent/planner.go", `"exp%d-planner"`,
			session.ID{Role: core.RolePlanner, ExplorationID: e}},
		// ARTEX's exported helper: the real code path, not a copy of the format.
		{"worker", agent.WorkerSessionID(e, intentID), "agent/worker.go", `"exp%d-worker-i%d"`,
			session.ID{Role: core.RoleWorker, ExplorationID: e, IntentID: intentID}},
		{"main", fmt.Sprintf("exp%d-main", e), "agent/mainagent.go", `"exp%d-main"`,
			session.ID{Role: core.RoleMainAgent, ExplorationID: e}},
		{"main segment", fmt.Sprintf("exp%d-main-s%d", e, mainSeg), "agent/mainagent.go", `"exp%d-main-s%d"`,
			session.ID{Role: core.RoleMainAgent, ExplorationID: e, MainSeg: mainSeg}},
		{"compactor", fmt.Sprintf("exp%d-compactor", e), "agent/compaction.go", `"exp%d-compactor"`,
			session.ID{Role: core.RoleCompactor, ExplorationID: e}},
		{"btw", fmt.Sprintf("exp%d-btw-%s", e, btwID), "server/side_questions.go", `"exp%d-btw-%s"`,
			session.ID{Role: core.RoleBtw, ExplorationID: e, BtwID: btwID}},
	}
}

// complete makes one model call the way ARTEX's loops do: Stream for
// streaming profiles, Complete for non-streaming ones.
func complete(ctx context.Context, prov llm.Provider, streaming bool) error {
	req := llm.CompletionRequest{System: []string{"header check"}, Messages: []llm.Message{llm.UserText("ping")}, MaxTokens: 16}
	if !streaming {
		_, _, _, err := prov.Complete(ctx, req)
		return err
	}
	for _, err := range prov.Stream(ctx, req) {
		if err != nil {
			return err
		}
	}
	return nil
}

type profileCase struct {
	name      string
	streaming bool
	opts      llmpolicy.Options
}

func profileCases(t *testing.T) []profileCase {
	return []profileCase{
		{"setup profile, streaming", true, setupOptions(t)},
		{"setup profile, non-streaming", false, setupOptions(t)},
		{"legacy header key without affinity options", true, llmpolicy.Options{}},
	}
}

// one asserts that exactly one request reached the chat completions path,
// with the profile's key and model, and returns it.
func one(t *testing.T, hits []hit, streaming bool) hit {
	t.Helper()
	if len(hits) != 1 {
		t.Fatalf("%d requests reached the server, want 1", len(hits))
	}
	h := hits[0]
	if h.path != "/v1/chat/completions" || !h.bearer || h.model != agentModel || h.stream != streaming {
		t.Fatalf("request: path %s, profile key sent %t, model %q, stream %t; want /v1/chat/completions, true, %q, %t",
			h.path, h.bearer, h.model, h.stream, agentModel, streaming)
	}
	return h
}

func TestSessionHeaderArrivesForEveryRole(t *testing.T) {
	srv, rec := newServer(t)
	for _, pc := range profileCases(t) {
		t.Run(pc.name, func(t *testing.T) {
			prov, err := profileConfig(srv.URL, pc.streaming, pc.opts).NewProvider()
			if err != nil {
				t.Fatalf("NewProvider: %v", err)
			}
			for _, rc := range roleCases() {
				t.Run(rc.name, func(t *testing.T) {
					ctx := transcript.WithSessionID(t.Context(), rc.sid)
					if err := complete(ctx, prov, pc.streaming); err != nil {
						t.Fatalf("model call: %v", err)
					}
					h := one(t, rec.take(), pc.streaming)
					if !h.present || h.session != rc.sid {
						t.Fatalf("%s: header present %t, value %q; want %q", headerKey, h.present, h.session, rc.sid)
					}
					got := session.Parse(h.session)
					want := rc.want
					want.Raw = rc.sid
					if got != want {
						t.Fatalf("artex-mcp parses %q as %+v, want %+v", h.session, got, want)
					}
					if !got.TaskBound() {
						t.Fatalf("%q is not task-bound for artex-mcp", h.session)
					}
				})
			}
			t.Run("no session on the context", func(t *testing.T) {
				if err := complete(t.Context(), prov, pc.streaming); err != nil {
					t.Fatalf("model call: %v", err)
				}
				if h := one(t, rec.take(), pc.streaming); h.present {
					t.Fatalf("%s sent without a session id: %q", headerKey, h.session)
				}
			})
		})
	}
}

// TestConnectionTestSession runs ARTEX's own "test connection" path, which
// makes up its session id itself.
func TestConnectionTestSession(t *testing.T) {
	srv, rec := newServer(t)
	for _, pc := range profileCases(t) {
		t.Run(pc.name, func(t *testing.T) {
			if _, reply, err := agent.TestConnection(t.Context(), profileConfig(srv.URL, pc.streaming, pc.opts)); err != nil || !strings.Contains(reply, "OK") {
				t.Fatalf("TestConnection: reply %q, err %v", reply, err)
			}
			h := one(t, rec.take(), pc.streaming)
			if !h.present || !strings.HasPrefix(h.session, "conntest-") {
				t.Fatalf("%s: present %t, value %q; want conntest-<id>", headerKey, h.present, h.session)
			}
			if got := session.Parse(h.session); got.Role != core.RoleConnTest || got.TaskBound() {
				t.Fatalf("artex-mcp parses %q as %+v, want a conntest session that is not task-bound", h.session, got)
			}
		})
	}
}

// TestSessionIDFormatsInARTEXSource pins the session id formats above to the
// ARTEX source this module compiles against, so a change of format in ARTEX
// (for example on main, under `make compat`) fails here.
func TestSessionIDFormatsInARTEXSource(t *testing.T) {
	out, err := exec.Command("go", "list", "-m", "-f", "{{.Dir}}", "github.com/Autumn-27/artex").Output()
	if err != nil {
		t.Fatalf("locate the ARTEX module: %v", err)
	}
	dir := strings.TrimSpace(string(out))
	for _, rc := range roleCases() {
		src, err := os.ReadFile(filepath.Join(dir, rc.source))
		if err != nil {
			t.Errorf("%s: %v", rc.name, err)
			continue
		}
		if !strings.Contains(string(src), rc.literal) {
			t.Errorf("%s: %s no longer contains the session id format %s", rc.name, rc.source, rc.literal)
		}
	}
	if src, err := os.ReadFile(filepath.Join(dir, "agent/provider.go")); err != nil || !strings.Contains(string(src), `"conntest-"`) {
		t.Errorf(`agent/provider.go no longer builds "conntest-" session ids (err %v)`, err)
	}
}
