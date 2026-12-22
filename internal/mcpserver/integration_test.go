package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"artex-mcp/internal/artexapi"
	"artex-mcp/internal/broker"
	"artex-mcp/internal/config"
	"artex-mcp/internal/core"
	"artex-mcp/test/fakeagent"
	"artex-mcp/test/fakes"
)

// fakeArtex is a minimal ARTEX HTTP server: just the routes the tested tools
// touch. It counts mutating calls so tests can prove a denied tool made none.
type fakeArtex struct {
	mu             sync.Mutex
	creates        int
	createIDs      []int64 // llm_profile_ids of the last create
	createSentIDs  bool    // whether the last create sent llm_profile_ids at all
	getTaskSeen    []int64
	profiles       []fakeProfile // nil serves defaultProfiles
	profilesStatus int           // non-zero answers GET /api/llm/profiles with this status
	failures       map[string]fakeFailure
	lists          fakeLists  // the paged lists served; a zero count answers 404
	goals          []fakeGoal // every task's goals; nil answers 404
}

// fakeGoal is one goal as GET /api/tasks/{id}/goals lists it.
type fakeGoal struct {
	ID        int64  `json:"id"`
	Text      string `json:"text"`
	VulnClass string `json:"vulnclass"`
	State     string `json:"state"`
}

// setGoals sets the goals the fake ARTEX serves.
func (f *fakeArtex) setGoals(gs ...fakeGoal) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.goals = gs
}

// goalList copies the goals as they are now.
func (f *fakeArtex) goalList() []fakeGoal {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.goals)
}

// fakeLists sizes the lists the fake ARTEX serves, each row with a long
// summary: the activity history (ids 1..History), one page of graph nodes
// and one page of traffic exchanges, each of a larger total. Approvals are
// pending approval requests, paged by ARTEX's rules.
type fakeLists struct {
	History                  int
	Nodes, NodesTotal        int
	Exchanges, ExchangeTotal int
	CaptureOff               bool
	Approvals                []artexapi.InterceptItem // newest first
}

// serveLists sets the paged lists the fake ARTEX serves.
func (f *fakeArtex) serveLists(l fakeLists) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lists = l
}

func (f *fakeArtex) listSizes() fakeLists {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lists
}

// fakeFailure is an error answer a route gives instead of its normal one.
type fakeFailure struct {
	status int
	body   string
}

// failRoute makes the route ("METHOD pattern") answer status with body.
func (f *fakeArtex) failRoute(route string, status int, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failures == nil {
		f.failures = map[string]fakeFailure{}
	}
	f.failures[route] = fakeFailure{status, body}
}

// failed answers the route's configured failure, if any.
func (f *fakeArtex) failed(w http.ResponseWriter, route string) bool {
	f.mu.Lock()
	ff, ok := f.failures[route]
	f.mu.Unlock()
	if !ok {
		return false
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(ff.status)
	_, _ = w.Write([]byte(ff.body))
	return true
}

// fakeProfile is one ARTEX LLM profile as GET /api/llm/profiles lists it.
type fakeProfile struct {
	ID    int64  `json:"id"`
	Model string `json:"model"`
}

// defaultProfiles: codex's and hermes's agent profiles, the generic agent
// profile, a direct provider and the upstream profile. codex's profile and the
// upstream profile each have a higher-id duplicate: the lowest id must win.
var defaultProfiles = []fakeProfile{
	{8, core.RouteUpstream},
	{1, "agent:codex"},
	{2, "agent:hermes"},
	{6, "agent:codex"},
	{3, "deepseek-chat"},
	{5, core.RouteAgent},
	{4, core.RouteUpstream},
}

func (f *fakeArtex) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/auth/login", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]any{"token": "artex-session-token"})
	})
	mux.HandleFunc("GET /api/me", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]any{"expires_at": time.Now().Add(24 * time.Hour).UTC()})
	})
	mux.HandleFunc("POST /api/auth/logout", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(200) })

	mux.HandleFunc("GET /api/tasks", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]any{"tasks": []any{
			taskJSON(1, 101, "Alpha"),
			taskJSON(2, 102, "Bravo"),
		}, "active": 0})
	})
	mux.HandleFunc("GET /api/tasks/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := pathInt(r.PathValue("id"))
		f.mu.Lock()
		f.getTaskSeen = append(f.getTaskSeen, id)
		f.mu.Unlock()
		writeJSON(w, taskJSON(id, 100+id, "Task"))
	})
	mux.HandleFunc("POST /api/tasks/{id}/control", func(w http.ResponseWriter, r *http.Request) {
		if f.failed(w, "POST /api/tasks/{id}/control") {
			return
		}
		writeJSON(w, map[string]any{"id": pathInt(r.PathValue("id")), "paused": true, "status": "paused"})
	})
	mux.HandleFunc("POST /api/tasks", func(w http.ResponseWriter, r *http.Request) {
		if f.failed(w, "POST /api/tasks") {
			return
		}
		var body struct {
			Name          string   `json:"name"`
			Turbo         bool     `json:"turbo"`
			LLMProfileIDs *[]int64 `json:"llm_profile_ids"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		f.creates++
		f.createIDs, f.createSentIDs = nil, body.LLMProfileIDs != nil
		if body.LLMProfileIDs != nil {
			f.createIDs = *body.LLMProfileIDs
		}
		f.mu.Unlock()
		t := taskJSON(77, 177, body.Name)
		t["turbo"] = body.Turbo
		writeJSON(w, t)
	})
	// The history pages back like ARTEX: the newest limit rows before
	// before, oldest first.
	mux.HandleFunc("GET /api/exploration/activity/history", func(w http.ResponseWriter, r *http.Request) {
		n := f.listSizes().History
		if n == 0 {
			http.NotFound(w, r)
			return
		}
		before, limit := int64(n+1), 20
		if v := r.URL.Query().Get("before"); v != "" {
			before = pathInt(v)
		}
		if v := r.URL.Query().Get("limit"); v != "" {
			limit = int(pathInt(v))
		}
		first := max(1, before-int64(limit))
		items := []any{}
		for seq := first; seq < before; seq++ {
			items = append(items, map[string]any{"seq": seq, "kind": "tool_result", "tool": "Bash", "summary": strings.Repeat("s", 100)})
		}
		writeJSON(w, map[string]any{"items": items, "snapshot_cursor": n, "earliest_cursor": first, "has_more": first > 1})
	})
	// The feed after since, oldest first; ids 1..History.
	mux.HandleFunc("GET /api/exploration/activity", func(w http.ResponseWriter, r *http.Request) {
		n, since := int64(f.listSizes().History), pathInt(r.URL.Query().Get("since"))
		items := []any{}
		for seq := since + 1; seq <= n; seq++ {
			items = append(items, map[string]any{"seq": seq, "kind": "tool_result", "tool": "Bash", "summary": fmt.Sprintf("row %d", seq)})
		}
		writeJSON(w, map[string]any{"items": items, "cursor": max(n, since)})
	})
	mux.HandleFunc("GET /api/exploration/nodes", func(w http.ResponseWriter, r *http.Request) {
		l := f.listSizes()
		if l.Nodes == 0 {
			http.NotFound(w, r)
			return
		}
		items := []any{}
		for id := l.Nodes; id > 0; id-- {
			items = append(items, map[string]any{"id": id, "type": "fact", "state": "confirmed", "payload": `{"summary":"` + strings.Repeat("n", 100) + `"}`})
		}
		writeJSON(w, map[string]any{"items": items, "total": l.NodesTotal, "page": 1, "size": l.Nodes})
	})
	mux.HandleFunc("GET /api/traffic", func(w http.ResponseWriter, r *http.Request) {
		l := f.listSizes()
		if l.Exchanges == 0 && !l.CaptureOff {
			http.NotFound(w, r)
			return
		}
		ex := []any{}
		for i := range l.Exchanges {
			ex = append(ex, map[string]any{"id": fmt.Sprintf("x%d", i+1), "method": "GET", "host": "target.example", "status": 200,
				"url": "http://target.example/" + strings.Repeat("p", 100)})
		}
		writeJSON(w, map[string]any{"enabled": !l.CaptureOff, "total": l.ExchangeTotal, "page": 1, "size": l.Exchanges, "exchanges": ex})
	})
	// A filter or a page selects ARTEX's paged list: 20 rows by default, 100 at
	// most. Without either it returns every row.
	mux.HandleFunc("GET /api/intercept/task/{id}", func(w http.ResponseWriter, r *http.Request) {
		if f.failed(w, "GET /api/intercept/task/{id}") {
			return
		}
		all := f.listSizes().Approvals
		if all == nil {
			http.NotFound(w, r)
			return
		}
		q := r.URL.Query()
		var items []artexapi.InterceptItem
		for _, it := range all {
			if s := q.Get("status"); s == "" || s == it.Status {
				items = append(items, it)
			}
		}
		total := len(items)
		if q.Get("status")+q.Get("page")+q.Get("size") != "" {
			page, size := int(max(pathInt(q.Get("page")), 1)), int(pathInt(q.Get("size")))
			if size == 0 {
				size = 20
			}
			size = min(size, 100)
			items = items[min((page-1)*size, total):min(page*size, total)]
		}
		if items == nil {
			items = []artexapi.InterceptItem{}
		}
		writeJSON(w, map[string]any{"items": items, "total": total})
	})
	mux.HandleFunc("GET /api/tasks/{id}/goals", func(w http.ResponseWriter, r *http.Request) {
		if f.failed(w, "GET /api/tasks/{id}/goals") {
			return
		}
		gs := f.goalList()
		if gs == nil {
			http.NotFound(w, r)
			return
		}
		writeJSON(w, map[string]any{"goals": gs})
	})
	// Like ARTEX, an edit replaces the text and the class: a class that is not
	// sent is dropped.
	mux.HandleFunc("PATCH /api/tasks/{id}/goals/{gid}", func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Text, VulnClass string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		defer f.mu.Unlock()
		for i := range f.goals {
			if g := &f.goals[i]; g.ID == pathInt(r.PathValue("gid")) {
				g.Text, g.VulnClass = body.Text, body.VulnClass
				writeJSON(w, *g)
				return
			}
		}
		http.NotFound(w, r)
	})
	mux.HandleFunc("GET /api/llm/profiles", func(w http.ResponseWriter, _ *http.Request) {
		f.mu.Lock()
		status, list := f.profilesStatus, f.profiles
		f.mu.Unlock()
		if status != 0 {
			w.WriteHeader(status)
			return
		}
		if list == nil {
			list = defaultProfiles
		}
		writeJSON(w, map[string]any{"profiles": list})
	})
	return mux
}

// setProfiles replaces the profiles ARTEX lists. Call it before the first
// lookup: artexapi caches the list for a minute.
func (f *fakeArtex) setProfiles(ps ...fakeProfile) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.profiles = append([]fakeProfile{}, ps...)
}

// failProfiles makes GET /api/llm/profiles answer 500.
func (f *fakeArtex) failProfiles() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.profilesStatus = http.StatusInternalServerError
}

// lastCreate returns the llm_profile_ids of the last create and whether the
// field was sent at all.
func (f *fakeArtex) lastCreate() ([]int64, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.createIDs, f.createSentIDs
}

func (f *fakeArtex) sawGetTask(id int64) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Contains(f.getTaskSeen, id)
}

func (f *fakeArtex) createCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.creates
}

func taskJSON(id, exp int64, name string) map[string]any {
	return map[string]any{
		"id": id, "exploration_id": exp, "name": name, "status": "running",
		"goals_total": 2, "goals_met": 1, "in_flight": 0,
		"findings": map[string]any{"critical": 0, "high": 1, "medium": 0, "low": 0},
		"turbo":    false,
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func pathInt(s string) int64 {
	var n int64
	for _, c := range s {
		if c < '0' || c > '9' {
			return n
		}
		n = n*10 + int64(c-'0')
	}
	return n
}

// testRig is a fully wired MCP server over httptest with a fake ARTEX.
type testRig struct {
	ts     *httptest.Server
	artex  *fakeArtex
	access *fakes.Access
	rec    *fakes.Recorder
}

func newRig(t *testing.T) *testRig {
	t.Helper()
	return newRigWith(t, nil)
}

// newRigWith is newRig with a hook that adjusts the server's dependencies.
func newRigWith(t *testing.T, adjust func(*Deps)) *testRig {
	t.Helper()
	return newRigCfg(t, adjust, nil)
}

// newRigCfg is newRigWith with a second hook that adjusts the configuration.
func newRigCfg(t *testing.T, adjust func(*Deps), adjustCfg func(*config.Config)) *testRig {
	t.Helper()
	fa := &fakeArtex{}
	artexSrv := httptest.NewServer(fa.handler())
	t.Cleanup(artexSrv.Close)

	api, err := artexapi.New(artexapi.Options{BaseURL: artexSrv.URL, Username: "svc", Password: config.NewSecret("pw")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { api.Close(context.Background()) })

	access := fakes.NewAccess()
	access.AddPrincipal(core.Principal{ID: "p-codex", Label: "codex", CreateTasks: true}, "tok-codex")
	access.AddPrincipal(core.Principal{ID: "p-hermes", Label: "hermes", CreateTasks: false}, "tok-hermes")
	access.Grant("p-codex", 1, core.GrantReview, core.GrantSession, core.GrantOperator)
	access.Grant("p-hermes", 2, core.GrantReview)

	rec := fakes.NewRecorder()
	routes := fakes.NewRouteStore()
	brk := broker.New(access, api, routes, rec, broker.Options{Now: time.Now})
	t.Cleanup(brk.Close)

	cfg := config.Default()
	cfg.MCP.AllowedOrigins = []string{"https://ok.example"}
	cfg.Review.SQLEnabled = false
	cfg.Artex.TranscriptsDir = ""
	if adjustCfg != nil {
		adjustCfg(cfg)
	}

	deps := Deps{
		Access: access, Recorder: rec, Resolver: api, Broker: brk, API: api,
		Profiles: api, Version: "test",
	}
	if adjust != nil {
		adjust(&deps)
	}
	srv, err := New(deps, Options{Config: cfg, EventsKey: []byte("test-key-test-key-test-key-test!")})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return &testRig{ts: ts, artex: fa, access: access, rec: rec}
}

func (r *testRig) connect(t *testing.T, token string) *fakeagent.Agent {
	t.Helper()
	a, err := fakeagent.Connect(t.Context(), r.ts.URL+"/mcp", token)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { a.Close() })
	return a
}

func TestToolListIsConditional(t *testing.T) {
	rig := newRig(t)
	a := rig.connect(t, "tok-codex")
	names, err := a.Tools(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	must := []string{"brain_status", "brain_next", "artex_tasks", "artex_task", "artex_task_create", "artex_review", "artex_events"}
	for _, m := range must {
		if !slices.Contains(names, m) {
			t.Errorf("tool %q should be registered", m)
		}
	}
	for _, off := range []string{"artex_sql", "artex_transcript"} {
		if slices.Contains(names, off) {
			t.Errorf("tool %q must not be registered (disabled)", off)
		}
	}
}

func TestBrainStatusOK(t *testing.T) {
	rig := newRig(t)
	a := rig.connect(t, "tok-codex")
	res, err := a.Status(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError {
		t.Fatalf("brain_status errored: %s", res.Text)
	}
}

func TestArtexTasksVisibilityFiltered(t *testing.T) {
	rig := newRig(t)
	a := rig.connect(t, "tok-codex")
	res, err := a.Call(t.Context(), "artex_tasks", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError {
		t.Fatalf("artex_tasks errored: %s", res.Text)
	}
	if !contains(res.Text, "Alpha") {
		t.Errorf("codex should see task 1 (Alpha): %s", res.Text)
	}
	if contains(res.Text, "Bravo") {
		t.Errorf("codex must NOT see task 2 (Bravo): %s", res.Text)
	}
}

func TestCrossTaskDenyBeforeSideEffect(t *testing.T) {
	rig := newRig(t)
	a := rig.connect(t, "tok-codex")
	// codex holds no grant on task 2.
	res, err := a.Call(t.Context(), "artex_task", map[string]any{"task": 2})
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError || !contains(res.Text, "access") {
		t.Fatalf("expected an access-denied tool error, got %s", res.Describe())
	}
	if rig.artex.sawGetTask(2) {
		t.Fatal("denied artex_task must not call ARTEX GetTask (no side effect before authorization)")
	}
	// A denied action is recorded.
	if !hasAction(rig.rec, "artex_task", 2, "deny") {
		t.Fatal("expected a recorded deny for artex_task on task 2")
	}
}

func TestArtexTaskAllowedReadsARTEX(t *testing.T) {
	rig := newRig(t)
	a := rig.connect(t, "tok-codex")
	res, err := a.Call(t.Context(), "artex_task", map[string]any{"task": 1})
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError {
		t.Fatalf("artex_task on task 1 should succeed: %s", res.Text)
	}
	if !rig.artex.sawGetTask(1) {
		t.Fatal("allowed artex_task should have called ARTEX GetTask")
	}
}

func TestTaskCreateRequiresPermission(t *testing.T) {
	rig := newRig(t)
	a := rig.connect(t, "tok-hermes") // CreateTasks=false
	res, err := a.Call(t.Context(), "artex_task_create", map[string]any{"name": "x", "goal": "y"})
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError || !contains(res.Text, "create-tasks") {
		t.Fatalf("hermes must be refused task creation, got %s", res.Describe())
	}
	if rig.artex.createCount() != 0 {
		t.Fatal("refused creation must not POST to ARTEX")
	}
}

// TestTaskCreateProfileRule: explicit llm_profile_ids keep the profile rule
// (plan §6.12) and, when allowed, reach ARTEX exactly as given.
func TestTaskCreateProfileRule(t *testing.T) {
	cases := []struct {
		name    string
		ids     []int64
		allowed bool
	}{
		{"another agent's profile", []int64{2}, false},   // agent:hermes
		{"the generic agent profile", []int64{5}, false}, // agent
		{"own agent profile then non-agent profiles", []int64{1, 4, 3}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rig := newRig(t)
			a := rig.connect(t, "tok-codex")
			res, err := a.Call(t.Context(), "artex_task_create", map[string]any{"name": "x", "goal": "y", "llm_profile_ids": tc.ids})
			if err != nil {
				t.Fatal(err)
			}
			if !tc.allowed {
				if !res.IsError {
					t.Fatalf("profiles %v must be refused, got %s", tc.ids, res.Describe())
				}
				if rig.artex.createCount() != 0 {
					t.Fatal("refused creation must not POST to ARTEX")
				}
				if !hasOutcome(rig.rec, "artex_task_create", "deny", outDenied) {
					t.Fatalf("expected a recorded deny, got %+v", rig.rec.Actions)
				}
				return
			}
			if res.IsError {
				t.Fatalf("profiles %v should be allowed: %s", tc.ids, res.Text)
			}
			if ids, _ := rig.artex.lastCreate(); !slices.Equal(ids, tc.ids) {
				t.Fatalf("ARTEX got llm_profile_ids %v, want %v", ids, tc.ids)
			}
		})
	}
}

// TestTaskCreateBrainResolvesChain: each brain value resolves to the right
// profile ids (the lowest id per model) and they reach ARTEX's create call.
func TestTaskCreateBrainResolvesChain(t *testing.T) {
	cases := []struct {
		name     string
		brain    string // "" omits the field
		wantIDs  []int64
		wantText string
	}{
		{"self", "self", []int64{1}, "LLM chain #1)"},
		{"self_then_upstream", "self_then_upstream", []int64{1, 4}, "LLM chain #1 → #4)"},
		{"upstream", "upstream", []int64{4}, "LLM chain #4)"},
		{"default", "default", nil, "LLM chain ARTEX default)"},
		{"omitted", "", nil, "LLM chain ARTEX default)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rig := newRig(t)
			a := rig.connect(t, "tok-codex")
			args := map[string]any{"name": "Zeta", "goal": "find a bug"}
			if tc.brain != "" {
				args["brain"] = tc.brain
			}
			res, err := a.Call(t.Context(), "artex_task_create", args)
			if err != nil {
				t.Fatal(err)
			}
			if res.IsError {
				t.Fatalf("creation failed: %s", res.Text)
			}
			if !contains(res.Text, tc.wantText) {
				t.Errorf("result should name the chain (%q): %s", tc.wantText, res.Text)
			}
			ids, sent := rig.artex.lastCreate()
			if n := rig.artex.createCount(); n != 1 {
				t.Fatalf("expected one ARTEX create, got %d", n)
			}
			// No ids means ARTEX's default chain: the field must not be sent at all.
			if sent != (tc.wantIDs != nil) || !slices.Equal(ids, tc.wantIDs) {
				t.Fatalf("ARTEX got llm_profile_ids %v (sent %t), want %v", ids, sent, tc.wantIDs)
			}
			if !hasAction(rig.rec, "artex_task_create", 77, "allow") {
				t.Fatal("expected a recorded allow for the new task")
			}
			for _, g := range []core.Grant{core.GrantSession, core.GrantReview, core.GrantOperator} {
				if !rig.access.Has("p-codex", 77, g) {
					t.Errorf("creator should hold %s on the new task", g)
				}
			}
		})
	}
}

// TestTaskCreateBrainRefusals: every refusal is a one-line tool error naming
// the fix, is recorded as a deny, and happens before any ARTEX create.
func TestTaskCreateBrainRefusals(t *testing.T) {
	noOwn := func(f *fakeArtex) {
		f.setProfiles(fakeProfile{2, "agent:hermes"}, fakeProfile{3, "deepseek-chat"}, fakeProfile{4, core.RouteUpstream})
	}
	noUpstream := func(f *fakeArtex) {
		f.setProfiles(fakeProfile{1, "agent:codex"}, fakeProfile{3, "deepseek-chat"})
	}
	noLookup := func(d *Deps) { d.Profiles = nil }
	cases := []struct {
		name    string
		adjust  func(*Deps)
		setup   func(*fakeArtex)
		args    map[string]any
		want    []string
		outcome string // the recorded deny's outcome; "" when the SDK rejects the input before the handler
	}{
		{"brain with llm_profile_ids", nil, nil,
			map[string]any{"brain": "self", "llm_profile_ids": []int64{1}},
			[]string{"brain and llm_profile_ids are mutually exclusive"}, outInvalid},
		{"default with llm_profile_ids", nil, nil,
			map[string]any{"brain": "default", "llm_profile_ids": []int64{3}},
			[]string{"brain and llm_profile_ids are mutually exclusive"}, outInvalid},
		{"value outside the enum", nil, nil,
			map[string]any{"brain": "codex"},
			[]string{"brain"}, ""},
		{"own profile missing", nil, noOwn,
			map[string]any{"brain": "self"},
			[]string{"model agent:codex", "`artex-mcp setup apply --labels codex`"}, outNotFound},
		{"own profile missing for self_then_upstream", nil, noOwn,
			map[string]any{"brain": "self_then_upstream"},
			[]string{"model agent:codex", "`artex-mcp setup apply --labels codex`"}, outNotFound},
		{"upstream profile missing", nil, noUpstream,
			map[string]any{"brain": "upstream"},
			[]string{"upstream profile (model upstream)", "`artex-mcp setup apply --labels codex`"}, outNotFound},
		{"upstream profile missing for self_then_upstream", nil, noUpstream,
			map[string]any{"brain": "self_then_upstream"},
			[]string{"upstream profile (model upstream)", "`artex-mcp setup apply --labels codex`"}, outNotFound},
		{"profile lookup fails", nil, (*fakeArtex).failProfiles,
			map[string]any{"brain": "self"},
			[]string{"cannot resolve brain=self", "no task was created"}, outUnavailable},
		{"no profile lookup configured", noLookup, nil,
			map[string]any{"brain": "upstream"},
			[]string{"cannot resolve brain=upstream", "no task was created"}, outUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rig := newRigWith(t, tc.adjust)
			if tc.setup != nil {
				tc.setup(rig.artex)
			}
			a := rig.connect(t, "tok-codex")
			args := map[string]any{"name": "x", "goal": "y"}
			maps.Copy(args, tc.args)
			res, err := a.Call(t.Context(), "artex_task_create", args)
			if err != nil {
				t.Fatal(err)
			}
			if !res.IsError {
				t.Fatalf("expected a tool error, got %s", res.Describe())
			}
			for _, w := range tc.want {
				if !contains(res.Text, w) {
					t.Errorf("error should contain %q: %q", w, res.Text)
				}
			}
			if n := rig.artex.createCount(); n != 0 {
				t.Fatalf("a refused creation must not POST to ARTEX, got %d create(s)", n)
			}
			if tc.outcome == "" {
				return
			}
			if contains(res.Text, "\n") {
				t.Errorf("the error must be one line: %q", res.Text)
			}
			if !hasOutcome(rig.rec, "artex_task_create", "deny", tc.outcome) {
				t.Errorf("expected a recorded deny with outcome %s, got %+v", tc.outcome, rig.rec.Actions)
			}
		})
	}
}

// TestBrainStatusNamesOwnProfile: brain_status names the caller's own ARTEX
// profile, and never fails because the lookup does.
func TestBrainStatusNamesOwnProfile(t *testing.T) {
	cases := []struct {
		name  string
		setup func(*fakeArtex)
		want  string
	}{
		{"found, lowest id", nil, "your ARTEX profile: #1 (agent:codex)"},
		{"missing", func(f *fakeArtex) { f.setProfiles(fakeProfile{2, "agent:hermes"}, fakeProfile{4, core.RouteUpstream}) },
			"your ARTEX profile: none — run artex-mcp setup apply --labels codex"},
		{"lookup fails", (*fakeArtex).failProfiles, "your ARTEX profile: unknown"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rig := newRig(t)
			if tc.setup != nil {
				tc.setup(rig.artex)
			}
			a := rig.connect(t, "tok-codex")
			res, err := a.Status(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if res.IsError {
				t.Fatalf("brain_status must not fail: %s", res.Text)
			}
			if !contains(res.Text, tc.want) {
				t.Fatalf("brain_status should contain %q:\n%s", tc.want, res.Text)
			}
		})
	}
}

func TestTaskCreateTurboGate(t *testing.T) {
	rig := newRig(t)
	a := rig.connect(t, "tok-codex")
	res, err := a.Call(t.Context(), "artex_task_create", map[string]any{"name": "x", "goal": "y", "turbo": true})
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError || !contains(res.Text, "allow_turbo") {
		t.Fatalf("turbo must be refused when the gate is off, got %s", res.Describe())
	}
}

func TestTaskCreateSucceedsAndGrantsCreator(t *testing.T) {
	rig := newRig(t)
	a := rig.connect(t, "tok-codex")
	res, err := a.Call(t.Context(), "artex_task_create", map[string]any{"name": "Zeta", "goal": "find a bug", "llm_profile_ids": []int64{1}})
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError {
		t.Fatalf("valid creation failed: %s", res.Text)
	}
	if rig.artex.createCount() != 1 {
		t.Fatalf("expected one ARTEX create, got %d", rig.artex.createCount())
	}
	// Creator gains session, review and operator on the new task (#77).
	for _, g := range []core.Grant{core.GrantSession, core.GrantReview, core.GrantOperator} {
		if !rig.access.Has("p-codex", 77, g) {
			t.Errorf("creator should hold %s on the new task", g)
		}
	}
}

// failingGrants is an Access whose automatic grants cannot be stored.
type failingGrants struct{ *fakes.Access }

func (failingGrants) GrantAuto(context.Context, string, int64, []core.Grant, string) error {
	return errors.New("disk full")
}

// ARTEX has the task even when its creator's access could not be stored: the
// answer says both, so that the agent does not create the task again.
func TestTaskCreateSaysWhenAccessWasNotGranted(t *testing.T) {
	rig := newRigWith(t, func(d *Deps) { d.Access = failingGrants{d.Access.(*fakes.Access)} })
	a := rig.connect(t, "tok-codex")
	res, err := a.Call(t.Context(), "artex_task_create", map[string]any{"name": "Zeta", "goal": "find a bug", "brain": "self"})
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError || !contains(res.Text, "created task #77") {
		t.Fatalf("the task exists: %s", res.Describe())
	}
	if contains(res.Text, "You now hold") || !contains(res.Text, "do not create it again") || !contains(res.Text, "token grant --label codex --task 77 session,review,operator") {
		t.Errorf("the answer hides that access was not granted:\n%s", res.Text)
	}
	if contains(res.Text, "disk full") {
		t.Errorf("the answer shows a server error:\n%s", res.Text)
	}
}

// ARTEX drops the vulnerability class of an edit that does not send one.
func TestGoalEditKeepsTheVulnClass(t *testing.T) {
	rig := newRig(t)
	rig.artex.setGoals(fakeGoal{ID: 4, Text: "other", VulnClass: "SSRF", State: "open"}, fakeGoal{ID: 5, Text: "old", VulnClass: "IDOR", State: "open"})
	a := rig.connect(t, "tok-codex")
	edit := func(args map[string]any) fakeagent.Result {
		t.Helper()
		args["task"], args["action"], args["goal"] = 1, "edit", 5
		res, err := a.Call(t.Context(), "artex_goal", args)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	if res := edit(map[string]any{"text": "new"}); res.IsError || !contains(res.Text, "IDOR") {
		t.Errorf("edit: %s", res.Describe())
	}
	if g := rig.artex.goalList()[1]; g.Text != "new" || g.VulnClass != "IDOR" {
		t.Errorf("after an edit without a class: %+v", g)
	}
	if res := edit(map[string]any{"text": "new", "vulnclass": "XSS"}); res.IsError {
		t.Errorf("edit: %s", res.Describe())
	}
	if g := rig.artex.goalList()[1]; g.VulnClass != "XSS" {
		t.Errorf("after an edit with a class: %+v", g)
	}
	// The class cannot be read, so the edit would drop it: nothing is changed.
	rig.artex.failRoute("GET /api/tasks/{id}/goals", 500, `{"error":"boom"}`)
	if res := edit(map[string]any{"text": "newer"}); !res.IsError {
		t.Errorf("edit without the current class: %s", res.Describe())
	}
	if g := rig.artex.goalList()[1]; g.Text != "new" || g.VulnClass != "XSS" {
		t.Errorf("after a refused edit: %+v", g)
	}
}

func TestGoalWaiveGate(t *testing.T) {
	rig := newRig(t)
	a := rig.connect(t, "tok-codex") // operator on task 1
	res, err := a.Call(t.Context(), "artex_goal", map[string]any{"task": 1, "action": "waive", "goal": 5, "reason": "n/a"})
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError || !contains(res.Text, "allow_goal_waive_delete") {
		t.Fatalf("waive must be gated off by default, got %s", res.Describe())
	}
}

func TestRevocationTakesEffectPerCall(t *testing.T) {
	rig := newRig(t)
	a := rig.connect(t, "tok-codex")
	if res, _ := a.Call(t.Context(), "artex_task", map[string]any{"task": 1}); res.IsError {
		t.Fatalf("precondition: codex should read task 1, got %s", res.Text)
	}
	rig.access.Revoke("p-codex", 1, core.GrantReview)
	res, _ := a.Call(t.Context(), "artex_task", map[string]any{"task": 1})
	if !res.IsError {
		t.Fatal("after revoking review, artex_task on task 1 must be denied")
	}
}

func TestPrompts(t *testing.T) {
	rig := newRig(t)
	a := rig.connect(t, "tok-codex")
	text, err := a.Prompt(t.Context(), "drive", map[string]string{"task": "5", "mode": "hybrid"})
	if err != nil {
		t.Fatal(err)
	}
	if !contains(text, "task 5") {
		t.Fatalf("drive prompt should mention task 5: %s", text)
	}
	text, err = a.Prompt(t.Context(), "new_task", map[string]string{"target": "https://target.example"})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"https://target.example", `brain="self"`, `brain="self_then_upstream"`} {
		if !contains(text, want) {
			t.Errorf("new_task prompt should contain %q: %s", want, text)
		}
	}
}

// --- helpers ---------------------------------------------------------------

func contains(hay, needle string) bool { return strings.Contains(hay, needle) }

func hasAction(rec *fakes.Recorder, op string, task int64, decision string) bool {
	for _, a := range rec.Actions {
		if a.Operation == op && a.TaskID == task && a.Decision == decision {
			return true
		}
	}
	return false
}

func hasOutcome(rec *fakes.Recorder, op, decision, outcome string) bool {
	for _, a := range rec.Actions {
		if a.Operation == op && a.Decision == decision && a.Outcome == outcome {
			return true
		}
	}
	return false
}
