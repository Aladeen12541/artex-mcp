package artexapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"artex-mcp/internal/config"
)

const (
	testUser     = "artex-mcp"
	testPassword = "pw-Very-Secret-123"
)

// fakeArtex is an in-process ARTEX: login, /api/me, logout and per-route
// handlers that run only with a valid bearer token.
type fakeArtex struct {
	t   *testing.T
	srv *httptest.Server

	mu          sync.Mutex
	clock       func() time.Time
	ttl         time.Duration
	seq         int
	valid       map[string]time.Time // token → expiry
	logins      int
	logouts     []string
	calls       []string // "METHOD /path?query" of authenticated calls
	bodies      map[string][]byte
	loginStatus []int // statuses to answer logins with before succeeding
	routes      map[string]http.HandlerFunc
}

func newFake(t *testing.T) *fakeArtex {
	f := &fakeArtex{
		t:      t,
		clock:  time.Now,
		ttl:    7 * 24 * time.Hour,
		valid:  map[string]time.Time{},
		bodies: map[string][]byte{},
		routes: map[string]http.HandlerFunc{},
	}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeArtex) handle(pattern string, h http.HandlerFunc) {
	f.mu.Lock()
	f.routes[pattern] = h
	f.mu.Unlock()
}

func (f *fakeArtex) json(pattern string, status int, v any) {
	f.handle(pattern, func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, status, v) })
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (f *fakeArtex) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	switch r.Method + " " + r.URL.Path {
	case "POST /api/auth/login":
		var in struct{ Username, Password string }
		_ = json.Unmarshal(body, &in)
		f.mu.Lock()
		f.logins++
		if len(f.loginStatus) > 0 {
			st := f.loginStatus[0]
			f.loginStatus = f.loginStatus[1:]
			f.mu.Unlock()
			if st == http.StatusTooManyRequests {
				w.Header().Set("Retry-After", "1")
			}
			writeJSON(w, st, map[string]string{"error": "refused"})
			return
		}
		if in.Username != testUser || in.Password != testPassword {
			f.mu.Unlock()
			writeJSON(w, 401, map[string]string{"error": "Invalid credentials"})
			return
		}
		f.seq++
		tok := fmt.Sprintf("jwt-%d-%s", f.seq, strings.Repeat("x", 20))
		f.valid[tok] = f.clock().Add(f.ttl)
		f.mu.Unlock()
		writeJSON(w, 200, map[string]string{"token": tok})
		return
	}
	tok, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	f.mu.Lock()
	exp, ok := f.valid[tok]
	f.mu.Unlock()
	if !ok {
		writeJSON(w, 401, map[string]string{"error": "Unauthorized"})
		return
	}
	switch r.Method + " " + r.URL.Path {
	case "GET /api/me":
		writeJSON(w, 200, map[string]any{"id": 2, "username": testUser, "auth_method": "password", "expires_at": exp.UTC()})
		return
	case "POST /api/auth/logout":
		f.mu.Lock()
		f.logouts = append(f.logouts, tok)
		delete(f.valid, tok)
		f.mu.Unlock()
		w.WriteHeader(204)
		return
	}
	call := r.Method + " " + r.URL.Path
	if r.URL.RawQuery != "" {
		call += "?" + r.URL.RawQuery
	}
	f.mu.Lock()
	f.calls = append(f.calls, call)
	f.bodies[r.Method+" "+r.URL.Path] = body
	h := f.routes[r.Method+" "+r.URL.Path]
	f.mu.Unlock()
	if h == nil {
		writeJSON(w, 404, map[string]string{"error": "no route"})
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	h(w, r)
}

func (f *fakeArtex) revokeAll() {
	f.mu.Lock()
	f.valid = map[string]time.Time{}
	f.mu.Unlock()
}

func (f *fakeArtex) stats() (logins int, calls []string, logouts []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.logins, append([]string(nil), f.calls...), append([]string(nil), f.logouts...)
}

func (f *fakeArtex) body(key string) []byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.bodies[key]
}

// opts returns client options for the fake with a recorded, instant sleep.
func (f *fakeArtex) opts(logs io.Writer, slept *[]time.Duration) Options {
	if logs == nil {
		logs = io.Discard
	}
	var mu sync.Mutex
	return Options{
		BaseURL:  f.srv.URL,
		Username: testUser,
		Password: config.NewSecret(testPassword),
		Logger:   slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		Sleep: func(_ context.Context, d time.Duration) error {
			mu.Lock()
			defer mu.Unlock()
			if slept != nil {
				*slept = append(*slept, d)
			}
			return nil
		},
	}
}
