package modelport_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"artex-mcp/internal/broker"
	"artex-mcp/internal/core"
	"artex-mcp/internal/modelport"
	"artex-mcp/internal/oai"
	"artex-mcp/test/fakes"
	"artex-mcp/test/fakeupstream"
)

const mpKey = "MP-KEY"

type mpHarness struct {
	ts  *httptest.Server
	b   *broker.Broker
	acc *fakes.Access
	res *fakes.Resolver
	fu  *fakeupstream.Server
	rec *fakes.Recorder
	cc  core.Principal
}

func newMP(t *testing.T, onAbsent string) *mpHarness {
	t.Helper()
	return newMPRoles(t, onAbsent, map[core.Role]string{
		core.RoleGoals: "agent", core.RolePlanner: "agent", core.RoleWorker: "agent",
		core.RoleMainAgent: "agent", core.RoleCompactor: "upstream", core.RoleBtw: "upstream",
	})
}

func newMPRoles(t *testing.T, onAbsent string, agentRoles map[core.Role]string) *mpHarness {
	t.Helper()
	acc := fakes.NewAccess()
	cc := core.Principal{ID: "p_cc", Label: "claude-code"}
	acc.AddPrincipal(cc, "tok")
	res := fakes.NewResolver()
	fu := fakeupstream.New()
	t.Cleanup(fu.Close)
	rec := fakes.NewRecorder()
	b := broker.New(acc, res, fakes.NewRouteStore(), rec, broker.Options{
		AttachTimeout:   100 * time.Millisecond,
		JanitorInterval: 10 * time.Millisecond,
	})
	t.Cleanup(b.Close)
	srv := modelport.New(b, res, acc, rec, modelport.Options{
		ModelPortKey:    mpKey,
		Upstream:        modelport.UpstreamConfig{BaseURL: fu.URL() + "/v1", APIKey: "UP", Model: "synthetic", HTTPClient: fu.Client()},
		AgentRoles:      agentRoles,
		DefaultOnAbsent: onAbsent,
		KeepAlive:       20 * time.Millisecond,
		AgentLabels:     func() []string { return []string{"claude-code"} },
	})
	ts := httptest.NewServer(srv.Routes())
	t.Cleanup(ts.Close)
	return &mpHarness{ts: ts, b: b, acc: acc, res: res, fu: fu, rec: rec, cc: cc}
}

func (h *mpHarness) post(t *testing.T, key, session, body string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, h.ts.URL+"/v1/chat/completions", strings.NewReader(body))
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	if session != "" {
		req.Header.Set("X-Artex-Session", session)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	return resp
}

func readBody(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}

func TestAuthRejectsBadKey(t *testing.T) {
	h := newMP(t, "fail")
	resp := h.post(t, "WRONG", "exp12-worker-i41", `{"model":"agent","messages":[]}`)
	body := readBody(t, resp)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", resp.StatusCode)
	}
	if !strings.Contains(body, "authentication_error") {
		t.Errorf("body = %s", body)
	}
	// And GET /v1/models also requires the key.
	req, _ := http.NewRequest(http.MethodGet, h.ts.URL+"/v1/models", nil)
	req.Header.Set("Authorization", "Bearer WRONG")
	resp2, _ := http.DefaultClient.Do(req)
	if resp2.StatusCode != http.StatusUnauthorized {
		t.Errorf("models status = %d, want 401", resp2.StatusCode)
	}
	resp2.Body.Close()
}

func TestModelsList(t *testing.T) {
	h := newMP(t, "fail")
	req, _ := http.NewRequest(http.MethodGet, h.ts.URL+"/v1/models", nil)
	req.Header.Set("Authorization", "Bearer "+mpKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	json.NewDecoder(resp.Body).Decode(&out)
	resp.Body.Close()
	ids := map[string]bool{}
	for _, m := range out.Data {
		ids[m.ID] = true
	}
	for _, want := range []string{"agent", "agent:claude-code", "upstream"} {
		if !ids[want] {
			t.Errorf("models missing %q (got %v)", want, ids)
		}
	}
}

func TestConnTestLocal(t *testing.T) {
	h := newMP(t, "fail")
	resp := h.post(t, mpKey, "conntest-abc123", `{"model":"agent","messages":[]}`)
	body := readBody(t, resp)
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if !strings.Contains(body, "connection OK") {
		t.Errorf("conntest body = %s", body)
	}
	// The fake upstream must not have been called for a local conntest.
	if n := h.fu.Requests(); n != 0 {
		t.Errorf("upstream called %d times for a local conntest", n)
	}
}

func TestConnTestUpstreamModel(t *testing.T) {
	h := newMP(t, "fail")
	h.fu.SetDefault(fakeupstream.Script{Content: "pong"})
	resp := h.post(t, mpKey, "conntest-abc", `{"model":"upstream","messages":[]}`)
	readBody(t, resp)
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if h.fu.Requests() != 1 {
		t.Errorf("conntest with upstream model should hit upstream once, got %d", h.fu.Requests())
	}
}

func TestCompactorAndBtwGoUpstream(t *testing.T) {
	for _, sess := range []string{"exp12-compactor", "exp12-btw-xyz"} {
		h := newMP(t, "fail")
		h.fu.SetDefault(fakeupstream.Script{Content: "up"})
		resp := h.post(t, mpKey, sess, `{"model":"agent","messages":[]}`)
		body := readBody(t, resp)
		if resp.StatusCode != 200 || !strings.Contains(body, "up") {
			t.Errorf("%s: status=%d body=%s", sess, resp.StatusCode, body)
		}
		if h.fu.Requests() != 1 {
			t.Errorf("%s: upstream calls = %d, want 1", sess, h.fu.Requests())
		}
	}
}

func TestExplicitUpstreamModel(t *testing.T) {
	h := newMP(t, "fail")
	h.fu.SetDefault(fakeupstream.Script{Content: "up"})
	resp := h.post(t, mpKey, "exp12-worker-i41", `{"model":"upstream","messages":[]}`)
	readBody(t, resp)
	if resp.StatusCode != 200 || h.fu.Requests() != 1 {
		t.Errorf("explicit upstream model should passthrough; status=%d calls=%d", resp.StatusCode, h.fu.Requests())
	}
}

func TestNoAgent503ExactBody(t *testing.T) {
	h := newMP(t, "fail")
	resp := h.post(t, mpKey, "exp12-planner", `{"model":"agent","messages":[]}`)
	body := readBody(t, resp)
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", resp.StatusCode)
	}
	var got map[string]map[string]string
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatalf("bad JSON: %v (%s)", err, body)
	}
	if got["error"]["message"] != "artex-mcp: no agent for task 12 role planner" {
		t.Errorf("message = %q", got["error"]["message"])
	}
	if got["error"]["type"] != "agent_unavailable" {
		t.Errorf("type = %q", got["error"]["type"])
	}
}

func TestUnresolvedTask503(t *testing.T) {
	h := newMP(t, "fail")
	h.res.Missing(99)
	resp := h.post(t, mpKey, "exp99-worker-i1", `{"model":"agent","messages":[]}`)
	body := readBody(t, resp)
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("unresolved task should 503, got %d (%s)", resp.StatusCode, body)
	}
}

func TestUnknownLabel503(t *testing.T) {
	h := newMP(t, "fail")
	resp := h.post(t, mpKey, "exp12-worker-i41", `{"model":"agent:ghost","messages":[]}`)
	body := readBody(t, resp)
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", resp.StatusCode)
	}
	if !strings.Contains(body, "unknown agent label ghost") {
		t.Errorf("body = %s", body)
	}
}

func TestGrantAutoAddressed(t *testing.T) {
	h := newMP(t, "fail")
	// claude-code starts with no grant on task 12.
	if h.acc.Has(h.cc.ID, 12, core.GrantSession) {
		t.Fatal("precondition: should not be granted yet")
	}
	resp := h.post(t, mpKey, "exp12-worker-i41", `{"model":"agent:claude-code","messages":[]}`)
	readBody(t, resp) // 503 (no agent), but GrantAuto ran first
	if !h.acc.Has(h.cc.ID, 12, core.GrantSession) || !h.acc.Has(h.cc.ID, 12, core.GrantReview) {
		t.Error("an agent:<label> turn must GrantAuto session+review to the label principal")
	}
}

func TestPassthroughRecordsUsage(t *testing.T) {
	h := newMP(t, "fail")
	h.fu.SetDefault(fakeupstream.Script{Content: "x", Usage: oai.Usage{PromptTokens: 11, CompletionTokens: 7}})
	resp := h.post(t, mpKey, "exp12-compactor", `{"model":"agent","messages":[]}`)
	readBody(t, resp)
	outs := h.rec.Outcomes()
	if len(outs) != 1 || outs[0] != core.OutcomeUpstreamed {
		t.Fatalf("outcomes = %v, want [upstreamed]", outs)
	}
}

// An agent model needs a task: conv-…, a missing or an unrecognised session
// header is refused with 503 agent_unavailable and never reaches the upstream
// or grants anything (plan §6.2, BUILD-SPEC §6.2).
func TestAgentModelWithoutTaskSession503(t *testing.T) {
	for _, sess := range []string{"conv-7", "", "garbage", "exp12-unknownrole", "expX-goals", "exp0-planner"} {
		for _, model := range []string{"agent", "agent:claude-code", "agent:ghost"} {
			h := newMP(t, "upstream")
			h.fu.SetDefault(fakeupstream.Script{Content: "leaked"})
			resp := h.post(t, mpKey, sess, `{"model":"`+model+`","messages":[]}`)
			body := readBody(t, resp)
			if resp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(body, `"agent_unavailable"`) {
				t.Errorf("session %q model %s: status=%d body=%s, want 503 agent_unavailable", sess, model, resp.StatusCode, body)
			}
			if n := h.fu.Requests(); n != 0 {
				t.Errorf("session %q model %s: upstream called %d times", sess, model, n)
			}
			if outs := h.rec.Outcomes(); len(outs) != 1 || outs[0] != core.OutcomeFailed {
				t.Errorf("session %q model %s: outcomes = %v, want [failed]", sess, model, outs)
			}
			if all, ids := h.acc.Tasks(h.cc.ID, core.GrantSession); all || len(ids) != 0 {
				t.Errorf("session %q model %s: a refused turn granted tasks %v", sess, model, ids)
			}
		}
	}
}

// Without an agent model, a session that is not bound to a task still passes
// through to the upstream.
func TestUpstreamModelWithoutTaskPassesThrough(t *testing.T) {
	for _, sess := range []string{"conv-7", "", "garbage"} {
		h := newMP(t, "fail")
		h.fu.SetDefault(fakeupstream.Script{Content: "up"})
		resp := h.post(t, mpKey, sess, `{"model":"upstream","messages":[]}`)
		body := readBody(t, resp)
		if resp.StatusCode != 200 || !strings.Contains(body, "up") || h.fu.Requests() != 1 {
			t.Errorf("session %q: status=%d calls=%d body=%s", sess, resp.StatusCode, h.fu.Requests(), body)
		}
	}
}

// compactor and btw follow routing.agent_roles: upstream by default (even for
// an unknown label), an agent route when configured so.
func TestCompactorBtwFollowAgentRoles(t *testing.T) {
	for _, sess := range []string{"exp12-compactor", "exp12-btw-q1"} {
		h := newMP(t, "fail")
		h.fu.SetDefault(fakeupstream.Script{Content: "up"})
		resp := h.post(t, mpKey, sess, `{"model":"agent:ghost","messages":[]}`)
		readBody(t, resp)
		if resp.StatusCode != 200 || h.fu.Requests() != 1 {
			t.Errorf("%s default roles: status=%d calls=%d, want an upstream passthrough", sess, resp.StatusCode, h.fu.Requests())
		}

		h = newMPRoles(t, "fail", map[core.Role]string{core.RoleCompactor: "agent", core.RoleBtw: "agent"})
		resp = h.post(t, mpKey, sess, `{"model":"agent","messages":[]}`)
		body := readBody(t, resp)
		if resp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(body, "no agent for task 12") || h.fu.Requests() != 0 {
			t.Errorf("%s routed to agents: status=%d calls=%d body=%s, want 503 (no agent attached)", sess, resp.StatusCode, h.fu.Requests(), body)
		}
	}
}

// agent:<label> must name a principal; an empty label is not "any agent".
func TestUnknownOrEmptyLabel503(t *testing.T) {
	for _, model := range []string{"agent:ghost", "agent:"} {
		h := newMP(t, "upstream")
		resp := h.post(t, mpKey, "exp12-goals", `{"model":"`+model+`","messages":[]}`)
		body := readBody(t, resp)
		if resp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(body, "unknown agent label") || h.fu.Requests() != 0 {
			t.Errorf("%s: status=%d calls=%d body=%s", model, resp.StatusCode, h.fu.Requests(), body)
		}
	}
}

// brain_release(to=upstream) pins the session: the released turn is copied from
// the upstream, and every later turn of that session passes straight through
// to the upstream (decide consults the broker) without queueing for agents.
func TestReleasedSessionStaysUpstream(t *testing.T) {
	h := newMP(t, "fail")
	h.acc.Grant(h.cc.ID, 12, core.GrantSession)
	h.fu.SetDefault(fakeupstream.Script{Content: "from-upstream"})
	ctx := context.Background()
	const sess = "exp12-worker-i41"
	body := `{"model":"agent","stream":true,"tools":[{"type":"function","function":{"name":"Bash","parameters":{"type":"object"}}}],"messages":[{"role":"user","content":"x"}]}`
	if _, err := h.b.Next(ctx, h.cc, broker.Filter{}, 0); err != nil { // attach
		t.Fatal(err)
	}

	type result struct {
		status int
		body   string
		err    error
	}
	first := make(chan result, 1)
	go func() {
		req, _ := http.NewRequest(http.MethodPost, h.ts.URL+"/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+mpKey)
		req.Header.Set("X-Artex-Session", sess)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			first <- result{err: err}
			return
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		first <- result{status: resp.StatusCode, body: string(b), err: err}
	}()

	sums, err := h.b.Next(ctx, h.cc, broker.Filter{}, 2*time.Second)
	if err != nil || len(sums) != 1 {
		t.Fatalf("next = %+v, %v", sums, err)
	}
	lease, _, _, err := h.b.Claim(ctx, h.cc, sums[0].Session)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.b.Release(ctx, h.cc, sess, lease, "upstream"); err != nil {
		t.Fatal(err)
	}
	r1 := <-first
	if r1.err != nil || r1.status != 200 || !strings.Contains(r1.body, "from-upstream") {
		t.Fatalf("released turn: status=%d err=%v body=%s", r1.status, r1.err, r1.body)
	}

	// The next turn of the session goes straight upstream, although an agent
	// is attached and the model names the agent route.
	if _, err := h.b.Next(ctx, h.cc, broker.Filter{}, 0); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	resp := h.post(t, mpKey, sess, body)
	got := readBody(t, resp)
	if resp.StatusCode != 200 || !strings.Contains(got, "from-upstream") {
		t.Fatalf("pinned turn: status=%d body=%s", resp.StatusCode, got)
	}
	if time.Since(start) > time.Second {
		t.Error("a pinned turn should not wait for an agent")
	}
	if n := h.fu.Requests(); n != 2 {
		t.Errorf("upstream calls = %d, want 2", n)
	}
	if st := h.b.Status(h.cc); len(st.Pending) != 0 || len(st.Pinned) != 1 {
		t.Errorf("status: pending %+v, pinned %+v; want no pending turn and one pinned session", st.Pending, st.Pinned)
	}
	// Another session of the task still follows its routes: nobody claims
	// it, so on_absent=fail answers 503 and the upstream is not called.
	resp = h.post(t, mpKey, "exp12-planner", `{"model":"agent","messages":[]}`)
	readBody(t, resp)
	if resp.StatusCode != http.StatusServiceUnavailable || h.fu.Requests() != 2 {
		t.Errorf("unpinned session: status %d, upstream calls %d; want 503 and 2", resp.StatusCode, h.fu.Requests())
	}
}

// Regression (found by the e2e suite's hybrid test): a turn routed upstream
// was recorded with task 0 even when its task was known, so per-task turn
// logs and status counts missed every upstream turn. Each upstream path now
// records the task: a role configured upstream, the upstream profile model,
// and a brain_route override.
func TestUpstreamTurnsRecordTheirTask(t *testing.T) {
	cases := []struct {
		name, session, body string
		route               map[core.Role]string
	}{
		{name: "compactor role", session: "exp12-compactor", body: `{"model":"agent","messages":[]}`},
		{name: "upstream model", session: "exp12-planner", body: `{"model":"upstream","messages":[]}`},
		{name: "brain_route override", session: "exp12-worker-i41", body: `{"model":"agent:claude-code","messages":[]}`,
			route: map[core.Role]string{core.RoleWorker: core.RouteUpstream}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newMP(t, "fail")
			h.res.Map(12, 7)
			h.fu.SetDefault(fakeupstream.Script{Content: "up"})
			if c.route != nil {
				h.acc.Grant(h.cc.ID, 7, core.GrantOperator)
				if _, err := h.b.SetRoute(context.Background(), h.cc, 7, c.route, ""); err != nil {
					t.Fatalf("set route: %v", err)
				}
			}
			resp := h.post(t, mpKey, c.session, c.body)
			readBody(t, resp)
			if resp.StatusCode != 200 || h.fu.Requests() != 1 {
				t.Fatalf("status %d, upstream calls %d; want a passthrough", resp.StatusCode, h.fu.Requests())
			}
			h.rec.Lock()
			defer h.rec.Unlock()
			if len(h.rec.Turns) != 1 {
				t.Fatalf("%d turn records, want 1", len(h.rec.Turns))
			}
			if tr := h.rec.Turns[0]; tr.TaskID != 7 || tr.RouteKind != "upstream" || tr.SessionID != c.session {
				t.Errorf("turn record: task %d route %s session %s; want task 7, upstream, %s", tr.TaskID, tr.RouteKind, tr.SessionID, c.session)
			}
		})
	}
}
