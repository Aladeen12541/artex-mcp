package artexapi

import (
	"maps"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// The profile list ARTEX 6519b6ed answers (LLMProfileDTO): ids as strings,
// a key hint and a masked proxy, never a key.
func profileListJSON() map[string]any {
	return map[string]any{"profiles": []any{
		map[string]any{"id": "5", "name": "Claude Code (MCP)", "format": "openai", "base_url": "http://artex-mcp:8790/v1",
			"model": "agent:claude-code", "api_key_hint": "…abcd", "proxy": "__masked__", "proxy_set": true,
			"session_header_key": "X-Artex-Session", "session_header_mode": "custom", "extra_body": "{}", "pool_exclude": true},
		map[string]any{"id": "6", "name": "DeepSeek", "format": "openai", "model": "deepseek-chat", "is_default": true},
		map[string]any{"id": 7, "name": "Any agent", "model": "agent"},
	}}
}

func TestProfileModels(t *testing.T) {
	f := newFake(t)
	var lists atomic.Int32
	var fail atomic.Bool
	f.handle("GET /api/llm/profiles", func(w http.ResponseWriter, _ *http.Request) {
		lists.Add(1)
		if fail.Load() {
			writeJSON(w, 500, map[string]string{"error": "db down"})
			return
		}
		writeJSON(w, 200, profileListJSON())
	})
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	advance := func(d time.Duration) { mu.Lock(); now = now.Add(d); mu.Unlock() }
	o := f.opts(nil, nil)
	o.Now = func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	cl := newClient(t, f, o)

	want := map[int64]string{5: "agent:claude-code", 6: "deepseek-chat", 7: "agent"}
	got, err := cl.ProfileModels(bg)
	if err != nil || !maps.Equal(got, want) {
		t.Fatalf("ProfileModels = %v, %v; want %v", got, err, want)
	}
	got[5] = "agent:mallory" // the caller's copy
	advance(ProfileModelsTTL - time.Second)
	if got, _ := cl.ProfileModels(bg); !maps.Equal(got, want) || lists.Load() != 1 {
		t.Fatalf("cached answer = %v after %d fetches", got, lists.Load())
	}
	advance(2 * time.Second)
	if got, _ := cl.ProfileModels(bg); !maps.Equal(got, want) || lists.Load() != 2 {
		t.Fatalf("expired cache: %v after %d fetches, want a refetch", got, lists.Load())
	}

	// Errors are not cached: the next call fetches again.
	advance(ProfileModelsTTL)
	fail.Store(true)
	if _, err := cl.ProfileModels(bg); StatusOf(err) != 500 {
		t.Fatalf("err = %v, want status 500", err)
	}
	fail.Store(false)
	if got, err := cl.ProfileModels(bg); err != nil || !maps.Equal(got, want) || lists.Load() != 4 {
		t.Fatalf("after an error: %v, %v, %d fetches", got, err, lists.Load())
	}
	if _, calls, _ := f.stats(); len(calls) != 4 {
		t.Fatalf("calls = %v", calls)
	}
}

func TestProfileModelsRejectsMalformed(t *testing.T) {
	for _, body := range []any{
		map[string]any{"profiles": []any{map[string]any{"id": "x", "model": "m"}}},
		map[string]any{"profiles": []any{map[string]any{"model": "m"}}},
		map[string]any{"profiles": "nope"},
	} {
		f := newFake(t)
		f.json("GET /api/llm/profiles", 200, body)
		cl := newClient(t, f, f.opts(nil, nil))
		if m, err := cl.ProfileModels(bg); err == nil {
			t.Errorf("body %v: ProfileModels = %v, want an error", body, m)
		}
	}
}
