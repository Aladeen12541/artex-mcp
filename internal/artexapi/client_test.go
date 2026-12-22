package artexapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"artex-mcp/internal/config"
)

var bg = context.Background()

func taskJSON(id, exp int64) map[string]any {
	return map[string]any{"id": i64(id), "exploration_id": exp, "name": "t", "status": "running", "turbo": false}
}

func newClient(t *testing.T, f *fakeArtex, o Options) *Client {
	t.Helper()
	cl, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cl.Close(bg) })
	return cl
}

func TestNewValidatesOptions(t *testing.T) {
	good := Options{BaseURL: "http://artex:8787", Username: "u", Password: config.NewSecret("p")}
	if _, err := New(good); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []Options{
		{BaseURL: "ftp://artex", Username: "u", Password: config.NewSecret("p")},
		{BaseURL: "http://u:p@artex", Username: "u", Password: config.NewSecret("p")},
		{BaseURL: "http://artex/api", Username: "u", Password: config.NewSecret("p")},
		{BaseURL: "http://artex?x=1", Username: "u", Password: config.NewSecret("p")},
		{BaseURL: "http://artex", Username: "", Password: config.NewSecret("p")},
		{BaseURL: "http://artex", Username: "u"},
	} {
		if _, err := New(bad); err == nil {
			t.Errorf("New(%+v) accepted", bad.BaseURL)
		}
	}
	cl, _ := New(good)
	tr, ok := cl.c.http.Transport.(*http.Transport)
	if !ok || tr.Proxy != nil {
		t.Error("default transport must not use an environment proxy")
	}
}

func TestLoginBearerAndReuse(t *testing.T) {
	f := newFake(t)
	f.handle("GET /api/tasks", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"tasks": []any{taskJSON(12, 34)}, "active": "12"})
	})
	cl := newClient(t, f, f.opts(nil, nil))
	for range 3 {
		list, err := cl.ListTasks(bg, 0)
		if err != nil {
			t.Fatal(err)
		}
		if len(list.Tasks) != 1 || list.Tasks[0].ID != 12 || list.Tasks[0].ExplorationID != 34 || list.Active != 12 {
			t.Fatalf("list = %+v", list)
		}
	}
	if logins, calls, _ := f.stats(); logins != 1 || len(calls) != 3 {
		t.Fatalf("logins=%d calls=%v", logins, calls)
	}
}

func TestReloginOnce(t *testing.T) {
	f := newFake(t)
	f.json("GET /api/tasks/7", 200, taskJSON(7, 70))
	cl := newClient(t, f, f.opts(nil, nil))
	if _, err := cl.GetTask(bg, 7); err != nil {
		t.Fatal(err)
	}
	f.revokeAll() // e.g. the service password changed: every session is revoked
	if _, err := cl.GetTask(bg, 7); err != nil {
		t.Fatalf("after revocation: %v", err)
	}
	if logins, _, _ := f.stats(); logins != 2 {
		t.Fatalf("logins = %d", logins)
	}

	// A route that keeps answering 401 is retried once, then reported.
	f.handle("GET /api/tasks/8", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, 401, map[string]string{"error": "Unauthorized"})
	})
	_, err := cl.GetTask(bg, 8)
	if StatusOf(err) != 401 {
		t.Fatalf("err = %v", err)
	}
	if logins, _, _ := f.stats(); logins != 3 {
		t.Fatalf("logins = %d, want exactly one more", logins)
	}
}

func TestLoginFailures(t *testing.T) {
	f := newFake(t)
	f.json("GET /api/tasks/1", 200, taskJSON(1, 1))
	o := f.opts(nil, nil)
	o.Password = config.NewSecret("wrong")
	cl := newClient(t, f, o)
	if _, err := cl.GetTask(bg, 1); StatusOf(err) != 401 {
		t.Fatalf("bad password: %v", err)
	}
	if logins, calls, _ := f.stats(); logins != 1 || len(calls) != 0 {
		t.Fatalf("logins=%d calls=%v", logins, calls)
	}

	// The login limiter's 429 is waited out once.
	var slept []time.Duration
	f2 := newFake(t)
	f2.json("GET /api/tasks/1", 200, taskJSON(1, 1))
	f2.loginStatus = []int{429}
	cl2 := newClient(t, f2, f2.opts(nil, &slept))
	if _, err := cl2.GetTask(bg, 1); err != nil {
		t.Fatal(err)
	}
	if len(slept) != 1 || slept[0] != time.Second {
		t.Fatalf("slept = %v", slept)
	}
}

func TestRetryAfter(t *testing.T) {
	f := newFake(t)
	var n atomic.Int32
	f.handle("GET /api/tasks/5", func(w http.ResponseWriter, _ *http.Request) {
		if n.Add(1) == 1 {
			w.Header().Set("Retry-After", "2")
			writeJSON(w, 429, map[string]string{"error": "slow down"})
			return
		}
		writeJSON(w, 200, taskJSON(5, 50))
	})
	f.handle("GET /api/tasks/6", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "30")
		writeJSON(w, 429, map[string]string{"error": "slow down"})
	})
	f.handle("GET /api/tasks/9", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "1")
		writeJSON(w, 429, map[string]string{"error": "slow down"})
	})
	var slept []time.Duration
	cl := newClient(t, f, f.opts(nil, &slept))
	if _, err := cl.GetTask(bg, 5); err != nil {
		t.Fatal(err)
	}
	if len(slept) != 1 || slept[0] != 2*time.Second {
		t.Fatalf("slept = %v", slept)
	}
	_, err := cl.GetTask(bg, 6)
	var e *Error
	if !errors.As(err, &e) || e.Status != 429 || e.RetryAfter != 30*time.Second || len(slept) != 1 {
		t.Fatalf("long Retry-After: %v slept=%v", err, slept)
	}
	if _, err := cl.GetTask(bg, 9); StatusOf(err) != 429 || len(slept) != 2 {
		t.Fatalf("second 429 must not be retried: %v slept=%v", err, slept)
	}
}

func TestRetryAfterParsing(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	for h, want := range map[string]time.Duration{
		"3": 3 * time.Second, "0": 0, "": time.Second, "soon": time.Second,
		now.Add(4 * time.Second).Format(http.TimeFormat): 4 * time.Second,
		now.Add(-time.Minute).Format(http.TimeFormat):    0,
	} {
		if got := retryAfter(h, now); got != want {
			t.Errorf("retryAfter(%q) = %v, want %v", h, got, want)
		}
	}
}

func TestAllowlistRefusesWithoutRequest(t *testing.T) {
	f := newFake(t)
	cl := newClient(t, f, f.opts(nil, nil))
	q := func(kv ...string) url.Values {
		v := url.Values{}
		for i := 0; i < len(kv); i += 2 {
			v.Add(kv[i], kv[i+1])
		}
		return v
	}
	cases := []struct {
		method, path string
		query        url.Values
		body         any
	}{
		{"GET", "/api/tasks/0", nil, nil},
		{"GET", "/api/tasks/01", nil, nil},
		{"GET", "/api/tasks/-1", nil, nil},
		{"GET", "/api/tasks/abc", nil, nil},
		{"GET", "/api/tasks/99999999999999999999", nil, nil},
		{"GET", "/api/tasks/1/../2", nil, nil},
		{"GET", "/api/tasks/", nil, nil},
		{"GET", "//api/tasks", nil, nil},
		{"GET", "/api/tasks?x=1", nil, nil},
		{"GET", "/api/tasks/%31", nil, nil},
		{"DELETE", "/api/tasks/1", nil, nil},
		{"POST", "/api/tasks/1/archive", nil, nil},
		{"GET", "/api/llm/profiles", q("id", "1"), nil},
		{"POST", "/api/llm/profiles", nil, map[string]string{"name": "x"}},
		{"DELETE", "/api/llm/profiles/1", nil, nil},
		{"POST", "/api/llm/profiles/active", nil, map[string]int{"id": 1}},
		{"POST", "/api/llm/models", nil, map[string]string{"base_url": "http://x"}},
		{"POST", "/api/auth/login", nil, map[string]string{"username": "x"}},
		{"GET", "/api/me", nil, nil},
		{"GET", "/api/settings", nil, nil},
		{"GET", "/api/exploration/findings", nil, nil},
		{"GET", "/api/exploration/findings", q("task", "active"), nil},
		{"GET", "/api/report", q("task", ""), nil},
		{"GET", "/api/report", q("task", "0"), nil},
		{"GET", "/api/report", q("task", "1", "task", "2"), nil},
		{"GET", "/api/report", q("task", "1", "format", "pdf"), nil},
		{"GET", "/api/stats", nil, nil},
		{"GET", "/api/traffic", q("q", "x"), nil},
		{"GET", "/api/traffic/exchange", q("id", "../../etc"), nil},
		{"GET", "/api/traffic/blob", q("hash", "ABC"), nil},
		{"GET", "/api/exploration/activity/history", q("task", "1", "session", "worker"), nil},
		{"GET", "/api/exploration/activity/history", q("task", "1", "limit", "-5"), nil},
		{"GET", "/api/exploration/nodes", q("task", "1", "kind", "goal,secret"), nil},
		{"GET", "/api/exploration/findings/3", nil, nil},
		{"GET", "/api/tasks/1", nil, map[string]string{"x": "y"}},
		{"POST", "/api/tasks/1/intents/2/rerun", nil, map[string]string{"x": "y"}},
		{"POST", "/api/chat", nil, map[string]string{"message": "hi"}},
	}
	for _, c := range cases {
		if _, err := cl.Do(bg, c.method, c.path, c.query, c.body); !errors.Is(err, ErrNotAllowed) {
			t.Errorf("%s %s %v: err = %v", c.method, c.path, c.query, err)
		}
	}
	if logins, calls, _ := f.stats(); logins != 0 || len(calls) != 0 {
		t.Fatalf("refused calls reached ARTEX: logins=%d calls=%v", logins, calls)
	}

	// The same shapes, well-formed, are allowed.
	f.json("GET /api/report", 200, "ok")
	if _, err := cl.Do(bg, "GET", "/api/report", q("task", "1"), nil); err != nil {
		t.Fatal(err)
	}
}

func TestRedirectRefused(t *testing.T) {
	var leaked atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leaked.Add(1)
	}))
	defer other.Close()
	f := newFake(t)
	f.handle("GET /api/tasks/3", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/steal", http.StatusFound)
	})
	cl := newClient(t, f, f.opts(nil, nil))
	_, err := cl.GetTask(bg, 3)
	var e *Error
	if !errors.As(err, &e) || e.Status != http.StatusFound || e.Reason != "redirect refused" {
		t.Fatalf("err = %v", err)
	}
	if leaked.Load() != 0 {
		t.Fatal("the redirect was followed")
	}
}

func TestErrorsCarryShortReasonOnly(t *testing.T) {
	f := newFake(t)
	f.json("POST /api/tasks/4/intents/9/messages", 409, map[string]string{"error": "intent is not paused\n\twith    spaces " + strings.Repeat("z", 400)})
	f.handle("GET /api/tasks/4", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, 500, map[string]string{"error": "pq: relation secret_table: row (password=hunter2)"})
	})
	cl := newClient(t, f, f.opts(nil, nil))
	_, err := cl.MessageIntent(bg, 4, 9, "hello", "req-1")
	var e *Error
	if !errors.As(err, &e) || e.Status != 409 {
		t.Fatalf("err = %v", err)
	}
	if !strings.HasPrefix(e.Reason, "intent is not paused with spaces zzz") || len([]rune(e.Reason)) > 161 || strings.Contains(err.Error(), "paused") {
		t.Errorf("reason = %q, Error() = %q", e.Reason, err.Error())
	}
	_, err = cl.GetTask(bg, 4)
	if !errors.As(err, &e) || e.Status != 500 || e.Reason != "" || strings.Contains(err.Error(), "hunter2") {
		t.Errorf("5xx error = %v (reason %q)", err, e.Reason)
	}
}

func TestResponseSizeLimit(t *testing.T) {
	f := newFake(t)
	f.handle("GET /api/report", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/markdown")
		_, _ = w.Write(bytes.Repeat([]byte("a"), 2048))
	})
	o := f.opts(nil, nil)
	o.MaxResponseBytes = 1024
	cl := newClient(t, f, o)
	if _, err := cl.Report(bg, 1); err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Fatalf("err = %v", err)
	}
	o.MaxResponseBytes = 4096
	cl2 := newClient(t, f, o)
	if md, err := cl2.Report(bg, 1); err != nil || len(md) != 2048 {
		t.Fatalf("report = %d bytes, %v", len(md), err)
	}
}

func TestConcurrentCallsLogInOnce(t *testing.T) {
	f := newFake(t)
	f.json("GET /api/tasks/2", 200, taskJSON(2, 20))
	cl := newClient(t, f, f.opts(nil, nil))
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := cl.GetTask(bg, 2); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if logins, calls, _ := f.stats(); logins != 1 || len(calls) != 20 {
		t.Fatalf("logins=%d calls=%d", logins, len(calls))
	}
}

func TestRefreshBeforeExpiryAndLogout(t *testing.T) {
	f := newFake(t)
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	f.clock, f.ttl = clock, 2*time.Hour
	f.json("GET /api/tasks/1", 200, taskJSON(1, 10))
	o := f.opts(nil, nil)
	o.Now = clock
	cl := newClient(t, f, o)
	if _, err := cl.GetTask(bg, 1); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	now = now.Add(30 * time.Minute) // 90 min left: more than the 1h margin
	mu.Unlock()
	if _, err := cl.GetTask(bg, 1); err != nil {
		t.Fatal(err)
	}
	if logins, _, _ := f.stats(); logins != 1 {
		t.Fatalf("refreshed too early: %d", logins)
	}
	mu.Lock()
	now = now.Add(40 * time.Minute) // 50 min left
	mu.Unlock()
	if _, err := cl.GetTask(bg, 1); err != nil {
		t.Fatal(err)
	}
	logins, _, logouts := f.stats()
	if logins != 2 || len(logouts) != 1 || !strings.HasPrefix(logouts[0], "jwt-1-") {
		t.Fatalf("logins=%d logouts=%v", logins, logouts)
	}

	cl.Close(bg)
	if _, _, logouts = f.stats(); len(logouts) != 2 || !strings.HasPrefix(logouts[1], "jwt-2-") {
		t.Fatalf("Close did not log out: %v", logouts)
	}
	if _, err := cl.GetTask(bg, 1); !errors.Is(err, ErrClosed) {
		t.Fatalf("after Close: %v", err)
	}
	cl.Close(bg) // idempotent
}

func TestCreateTaskAlwaysSendsTurbo(t *testing.T) {
	f := newFake(t)
	f.json("POST /api/tasks", 201, taskJSON(40, 400))
	cl := newClient(t, f, f.opts(nil, nil))
	task, err := cl.CreateTask(bg, CreateTaskRequest{Name: "n", Goal: "find bugs"})
	if err != nil || task.ID != 40 {
		t.Fatalf("CreateTask = %+v, %v", task, err)
	}
	var sent map[string]any
	if err := json.Unmarshal(f.body("POST /api/tasks"), &sent); err != nil {
		t.Fatal(err)
	}
	if v, ok := sent["turbo"]; !ok || v != false {
		t.Fatalf("turbo not sent explicitly: %v", sent)
	}
	if _, err := cl.CreateTask(bg, CreateTaskRequest{}); err == nil {
		t.Error("empty task accepted")
	}
	// CreateTask primes the resolver.
	if id, ok, err := cl.TaskForExploration(bg, 400); err != nil || !ok || id != 40 {
		t.Fatalf("resolver after create = %d %v %v", id, ok, err)
	}
	if _, calls, _ := f.stats(); len(calls) != 1 {
		t.Fatalf("resolver hit made calls: %v", calls)
	}
}

func TestTypedHelpersSendExplicitTask(t *testing.T) {
	f := newFake(t)
	f.json("GET /api/exploration/activity/history", 200, map[string]any{"items": []any{map[string]any{"seq": 5, "intent_id": "9", "kind": "tool_use"}}, "has_more": true})
	f.json("GET /api/exploration/activity", 200, map[string]any{"items": []any{}, "cursor": 7})
	f.json("GET /api/exploration/nodes", 200, map[string]any{"items": []any{map[string]any{"id": "3", "type": "intent", "payload": `{"summary":"s"}`}}, "total": 1, "edges": []any{map[string]any{"src": "1", "dst": "3", "rel": "spawns"}}})
	f.json("POST /api/chat", 202, map[string]string{"status": "accepted", "mode": "llm"})
	f.json("POST /api/tasks/3/intents/4/control", 200, map[string]any{"id": 4, "state": "paused"})
	f.json("POST /api/tasks/3/extend", 200, map[string]any{"id": "3", "added_seconds": 60, "deadline_at": 1700000000})
	cl := newClient(t, f, f.opts(nil, nil))

	h, err := cl.ActivityHistory(bg, 3, HistoryQuery{Session: "intent:9", Limit: 50})
	if err != nil || len(h.Items) != 1 || h.Items[0].IntentID != 9 || !h.HasMore {
		t.Fatalf("history = %+v, %v", h, err)
	}
	if _, err := cl.Activity(bg, 3, 5, 10, 0); err != nil {
		t.Fatal(err)
	}
	np, err := cl.Nodes(bg, 3, NodeQuery{Kinds: []string{"intent", "fact"}, States: []string{"running"}, Size: 10})
	if err != nil || np.Items[0].ID != 3 || np.Edges[0].Dst != 3 {
		t.Fatalf("nodes = %+v, %v", np, err)
	}
	if res, err := cl.Chat(bg, 3, "status?"); err != nil || res.Mode != "llm" {
		t.Fatalf("chat = %+v, %v", res, err)
	}
	if res, err := cl.ControlIntent(bg, 3, 4, IntentPause, "", ""); err != nil || res.ID != 4 || res.State != "paused" {
		t.Fatalf("control = %+v, %v", res, err)
	}
	if res, err := cl.ExtendTask(bg, 3, 60); err != nil || res.ID != 3 || res.DeadlineAt != 1700000000 {
		t.Fatalf("extend = %+v, %v", res, err)
	}
	_, calls, _ := f.stats()
	want := []string{
		"GET /api/exploration/activity/history?limit=50&session=intent%3A9&task=3",
		"GET /api/exploration/activity?limit=10&since=5&task=3",
		"GET /api/exploration/nodes?kind=intent%2Cfact&size=10&state=running&task=3",
		"POST /api/chat?task=3",
		"POST /api/tasks/3/intents/4/control",
		"POST /api/tasks/3/extend",
	}
	if strings.Join(calls, "\n") != strings.Join(want, "\n") {
		t.Fatalf("calls:\n%s", strings.Join(calls, "\n"))
	}

	// Client-side validation happens before any request.
	bad := []error{
		func() error { _, err := cl.ExtendTask(bg, 3, 0); return err }(),
		func() error { _, err := cl.ExtendTask(bg, 3, 3601); return err }(),
		func() error { _, err := cl.ControlTask(bg, 3, "stop"); return err }(),
		func() error { _, err := cl.ControlIntent(bg, 3, 4, IntentCancel, "", ""); return err }(),
		func() error { _, err := cl.ControlIntent(bg, 3, 4, IntentPause, "", "medium"); return err }(),
		func() error { _, err := cl.MessageIntent(bg, 3, 4, strings.Repeat("é", 4001), "r"); return err }(),
		func() error { _, err := cl.MessageIntent(bg, 3, 4, "hi", "bad id"); return err }(),
		func() error { _, err := cl.WaiveGoal(bg, 3, 4, " "); return err }(),
		func() error { _, err := cl.ActivityHistory(bg, 3, HistoryQuery{Limit: 501}); return err }(),
		func() error { _, err := cl.PatchFinding(bg, 3, 4, FindingPatch{}); return err }(),
		func() error { s := "bogus"; _, err := cl.PatchFinding(bg, 3, 4, FindingPatch{Status: &s}); return err }(),
	}
	for i, err := range bad {
		if err == nil {
			t.Errorf("bad call %d accepted", i)
		}
	}
	if _, calls2, _ := f.stats(); len(calls2) != len(calls) {
		t.Fatalf("validation failures reached ARTEX: %v", calls2[len(calls):])
	}
}

func TestFindingOwnership(t *testing.T) {
	f := newFake(t)
	f.handle("GET /api/exploration/findings/11", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("context_task") {
		case "3":
			writeJSON(w, 200, map[string]any{"id": "11", "finding_id": "11", "task_id": "3", "severity": "high"})
		case "5": // inherited by task 5 from task 3
			writeJSON(w, 200, map[string]any{"id": "11", "finding_id": "11", "task_id": "3", "inherited": true})
		default:
			writeJSON(w, 404, map[string]string{"error": "finding not available in task context"})
		}
	})
	f.json("PATCH /api/exploration/findings/11", 200, map[string]any{"id": "11", "status": "confirmed"})
	f.json("POST /api/exploration/findings/11/deepen", 200, map[string]any{"task_id": "3", "intent_id": "77", "state": "open", "queued": false})
	f.json("GET /api/exploration/findings/11/retests", 200, map[string]any{"retests": []any{}})
	cl := newClient(t, f, f.opts(nil, nil))

	if fd, err := cl.Finding(bg, 3, 11); err != nil || fd.TaskID != 3 {
		t.Fatalf("Finding = %+v, %v", fd, err)
	}
	if _, err := cl.Finding(bg, 4, 11); !errors.Is(err, ErrFindingNotInTask) {
		t.Fatalf("foreign task: %v", err)
	}
	if _, err := cl.FindingRetests(bg, 5, 11); err != nil {
		t.Fatalf("inherited read: %v", err)
	}
	st := "confirmed"
	if _, err := cl.PatchFinding(bg, 5, 11, FindingPatch{Status: &st}); !errors.Is(err, ErrFindingNotInTask) {
		t.Fatalf("inherited patch: %v", err)
	}
	if _, err := cl.DeepenFinding(bg, 4, 11, "dig"); !errors.Is(err, ErrFindingNotInTask) {
		t.Fatalf("foreign deepen: %v", err)
	}
	_, calls, _ := f.stats()
	for _, c := range calls {
		if strings.HasPrefix(c, "PATCH") || strings.HasPrefix(c, "POST") {
			t.Fatalf("refused change reached ARTEX: %s", c)
		}
	}
	if fd, err := cl.PatchFinding(bg, 3, 11, FindingPatch{Status: &st}); err != nil || fd.Status != "confirmed" {
		t.Fatalf("own patch = %+v, %v", fd, err)
	}
	if d, err := cl.DeepenFinding(bg, 3, 11, "dig"); err != nil || d.IntentID != 77 {
		t.Fatalf("own deepen = %+v, %v", d, err)
	}
}

func TestTrafficExchangeOwnership(t *testing.T) {
	f := newFake(t)
	const ts = 1766318400
	f.json("GET /api/traffic/exchange", 200, map[string]any{"id": "1766318400-0007", "ts": ts, "req": "GET / HTTP/1.1", "resp": "HTTP/1.1 200 OK"})
	f.handle("GET /api/traffic", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		at := time.Unix(ts, 0).UTC().Format(time.RFC3339)
		if q.Get("since") != at || q.Get("until") != at {
			t.Errorf("window = %s..%s", q.Get("since"), q.Get("until"))
		}
		var ex []any
		if q.Get("task_id") == "3" {
			ex = append(ex, map[string]any{"id": "1766318400-0007", "task_id": "3"})
		}
		writeJSON(w, 200, map[string]any{"enabled": true, "exchanges": ex, "total": len(ex)})
	})
	cl := newClient(t, f, f.opts(nil, nil))
	if raw, err := cl.TrafficExchange(bg, 3, "1766318400-0007"); err != nil || !strings.Contains(string(raw), "HTTP/1.1 200") {
		t.Fatalf("own exchange = %s, %v", raw, err)
	}
	if _, err := cl.TrafficExchange(bg, 4, "1766318400-0007"); !errors.Is(err, ErrExchangeNotInTask) {
		t.Fatalf("foreign exchange: %v", err)
	}
}

func TestResolver(t *testing.T) {
	f := newFake(t)
	var lists atomic.Int32
	f.handle("GET /api/tasks", func(w http.ResponseWriter, _ *http.Request) {
		lists.Add(1)
		writeJSON(w, 200, map[string]any{"tasks": []any{taskJSON(1, 100), taskJSON(2, 200)}, "active": ""})
	})
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	o := f.opts(nil, nil)
	o.Now = func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	cl := newClient(t, f, o)

	if id, ok, err := cl.TaskForExploration(bg, 200); err != nil || !ok || id != 2 {
		t.Fatalf("miss = %d %v %v", id, ok, err)
	}
	if id, ok, _ := cl.TaskForExploration(bg, 100); !ok || id != 1 || lists.Load() != 1 {
		t.Fatalf("hit = %d %v, lists %d", id, ok, lists.Load())
	}
	if _, ok, err := cl.TaskForExploration(bg, 999); ok || err != nil || lists.Load() != 1 {
		t.Fatalf("throttled miss refreshed: lists %d", lists.Load())
	}
	mu.Lock()
	now = now.Add(2 * time.Second)
	mu.Unlock()
	if _, ok, _ := cl.TaskForExploration(bg, 999); ok || lists.Load() != 2 {
		t.Fatalf("miss after throttle: lists %d", lists.Load())
	}
	if _, ok, _ := cl.TaskForExploration(bg, 0); ok {
		t.Fatal("exploration 0 resolved")
	}
}

func TestSetupAllowlist(t *testing.T) {
	f := newFake(t)
	f.json("GET /api/llm/profiles", 200, map[string]any{"profiles": []any{map[string]any{"id": "5", "name": "Claude Code (MCP)", "model": "agent:claude-code", "session_header_mode": "custom"}}})
	f.json("POST /api/llm/profiles", 200, map[string]any{"id": 6})
	f.json("DELETE /api/llm/profiles/6", 200, map[string]any{"deleted": 6})
	s, err := NewSetup(f.opts(nil, nil))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close(bg)
	ps, err := s.Profiles(bg)
	if err != nil || len(ps) != 1 || ps[0].ID != 5 || ps[0].SessionHeaderMode != "custom" {
		t.Fatalf("Profiles = %+v, %v", ps, err)
	}
	id, err := s.CreateProfile(bg, ProfileSpec{Name: "Codex (MCP)", BaseURL: "http://artex-mcp:8790/v1", Model: "agent:codex",
		APIKey: config.NewSecret("model-port-key"), SessionHeaderKey: "X-Artex-Session"})
	if err != nil || id != 6 {
		t.Fatalf("CreateProfile = %d, %v", id, err)
	}
	var sent map[string]any
	_ = json.Unmarshal(f.body("POST /api/llm/profiles"), &sent)
	if sent["api_key"] != "model-port-key" || sent["session_header_mode"] != "custom" || sent["format"] != "openai" || sent["model"] != "agent:codex" {
		t.Fatalf("profile body = %v", sent)
	}
	if err := s.DeleteProfile(bg, 6); err != nil {
		t.Fatal(err)
	}
	// Runtime routes are not reachable through Setup, nor setup routes through Client.
	if _, err := s.c.do(bg, "GET", "/api/tasks", nil, nil); !errors.Is(err, ErrNotAllowed) {
		t.Fatalf("setup reached a runtime route: %v", err)
	}
	if _, err := s.CreateProfile(bg, ProfileSpec{Name: "x"}); err == nil {
		t.Fatal("incomplete profile accepted")
	}
}

func TestSecretsNeverLogged(t *testing.T) {
	var logs bytes.Buffer
	f := newFake(t)
	f.json("GET /api/tasks/1", 200, taskJSON(1, 1))
	f.json("POST /api/tasks/1/goals", 422, map[string]string{"error": "goal text has secret-goal-text"})
	cl := newClient(t, f, f.opts(&logs, nil))
	if _, err := cl.GetTask(bg, 1); err != nil {
		t.Fatal(err)
	}
	f.revokeAll()
	if _, err := cl.GetTask(bg, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := cl.AddGoal(bg, 1, "secret-goal-text", ""); err == nil {
		t.Fatal("expected 422")
	}
	cl.Close(bg)
	bad := newClient(t, f, Options{BaseURL: f.srv.URL, Username: testUser, Password: config.NewSecret("wrong-" + testPassword), Logger: slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))})
	_, _ = bad.GetTask(bg, 1)

	out := logs.String()
	for _, secret := range []string{testPassword, "jwt-", "secret-goal-text", "Bearer"} {
		if strings.Contains(out, secret) {
			t.Fatalf("log contains %q:\n%s", secret, out)
		}
	}
	if !strings.Contains(out, "route=/api/tasks/{id}") {
		t.Fatalf("expected route patterns in debug logs:\n%s", out)
	}
}
