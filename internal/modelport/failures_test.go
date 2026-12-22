package modelport_test

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"artex-mcp/internal/broker"
	"artex-mcp/internal/core"
	"artex-mcp/internal/modelport"
	"artex-mcp/test/fakes"
	"artex-mcp/test/fakeupstream"
)

const agentBody = `{"model":"agent","stream":true,"tools":[{"type":"function","function":{"name":"Bash","parameters":{"type":"object"}}}],"messages":[{"role":"user","content":"x"}]}`

// answer is what ARTEX received: err is set when the response broke off.
type answer struct {
	status int
	body   string
	err    error
}

func ask(ctx context.Context, url, session, body string) answer {
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, url+"/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+mpKey)
	req.Header.Set("X-Artex-Session", session)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return answer{err: err}
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	return answer{resp.StatusCode, string(b), err}
}

func askLater(ctx context.Context, url, session, body string) <-chan answer {
	ch := make(chan answer, 1)
	go func() { ch <- ask(ctx, url, session, body) }()
	return ch
}

// lastTurn waits for the n-th turn record.
func lastTurn(t *testing.T, rec *fakes.Recorder, n int) core.TurnRecord {
	t.Helper()
	for range 200 {
		rec.Lock()
		if len(rec.Turns) >= n {
			defer rec.Unlock()
			return rec.Turns[n-1]
		}
		rec.Unlock()
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("turn record %d was never written", n)
	return core.TurnRecord{}
}

// overUpstream is a model port whose upstream is base.
func overUpstream(t *testing.T, base string) (string, *fakes.Recorder) {
	t.Helper()
	acc, res, rec := fakes.NewAccess(), fakes.NewResolver(), fakes.NewRecorder()
	b := broker.New(acc, res, fakes.NewRouteStore(), rec, broker.Options{})
	t.Cleanup(b.Close)
	s := modelport.New(b, res, acc, rec, modelport.Options{ModelPortKey: mpKey,
		Upstream: modelport.UpstreamConfig{BaseURL: base + "/v1", APIKey: "UP", Model: "m"}})
	ts := httptest.NewServer(s.Routes())
	t.Cleanup(ts.Close)
	return ts.URL, rec
}

// A provider that cannot be reached is an error to ARTEX, which then retries
// or fails over. It used to receive an empty 200.
func TestUnreachableUpstreamIs502(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	url, rec := overUpstream(t, "http://"+addr)
	a := ask(t.Context(), url, "exp12-planner", `{"model":"upstream","stream":true,"messages":[]}`)
	if a.status != http.StatusBadGateway || !strings.Contains(a.body, "upstream_error") {
		t.Errorf("ARTEX got %+v, want a 502 with an error body", a)
	}
	if strings.Contains(a.body, addr) {
		t.Errorf("the error names the upstream's address: %s", a.body)
	}
	if o := lastTurn(t, rec, 1).Outcome; o != core.OutcomeFailed {
		t.Errorf("outcome %q, want failed", o)
	}
}

// An answer the provider breaks off must not look complete to ARTEX.
func TestBrokenUpstreamAnswerIsNotComplete(t *testing.T) {
	for _, tc := range []struct{ name, contentType, part string }{
		{"stream", "text/event-stream", "data: {\"choices\":[{\"delta\":{\"content\":\"half an ans\"}}]}\n\n"},
		{"json", "application/json", `{"choices":[{"message":{"content":"half an ans`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", tc.contentType)
				io.WriteString(w, tc.part)
				w.(http.Flusher).Flush()
				panic(http.ErrAbortHandler)
			}))
			defer up.Close()
			url, rec := overUpstream(t, up.URL)
			a := ask(t.Context(), url, "exp12-planner", `{"model":"upstream","stream":true,"messages":[]}`)
			if a.err == nil && a.status == http.StatusOK {
				t.Errorf("ARTEX got %+v: a cut answer that looks complete", a)
			}
			if o := lastTurn(t, rec, 1).Outcome; o != core.OutcomeFailed {
				t.Errorf("outcome %q, want failed", o)
			}
		})
	}
}

// A provider's refusal reaches ARTEX as it is, and is not logged as served.
func TestUpstreamRefusalIsRecordedAsFailed(t *testing.T) {
	h := newMP(t, "fail")
	h.fu.SetDefault(fakeupstream.Script{Status: http.StatusTooManyRequests})
	a := ask(t.Context(), h.ts.URL, "exp12-planner", `{"model":"upstream","messages":[]}`)
	if a.status != http.StatusTooManyRequests {
		t.Errorf("ARTEX got %d, want the provider's 429", a.status)
	}
	if o := lastTurn(t, h.rec, 1).Outcome; o != core.OutcomeFailed {
		t.Errorf("outcome %q, want failed", o)
	}
}

// held is a model port with one claimed agent turn whose stream is open.
func held(t *testing.T) (h *mpHarness, session, lease string, artex <-chan answer, hangUp context.CancelFunc) {
	t.Helper()
	h = newMP(t, "fail")
	h.acc.Grant(h.cc.ID, 12, core.GrantSession)
	session = "exp12-worker-i41"
	h.b.Next(t.Context(), h.cc, broker.Filter{}, 0)
	ctx, cancel := context.WithCancel(t.Context())
	artex = askLater(ctx, h.ts.URL, session, agentBody)
	if sums, err := h.b.Next(t.Context(), h.cc, broker.Filter{}, 2*time.Second); err != nil || len(sums) != 1 {
		t.Fatalf("next = %+v, %v", sums, err)
	}
	lease, _, _, err := h.b.Claim(t.Context(), h.cc, session)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(60 * time.Millisecond) // the headers are out
	return h, session, lease, artex, cancel
}

// The turn log names the agent that answered, not the first one to claim.
func TestTurnLogNamesTheAgentThatAnswered(t *testing.T) {
	h, sess, lease, artex, _ := held(t)
	codex := core.Principal{ID: "p_codex", Label: "codex"}
	h.acc.AddPrincipal(codex, "tok2")
	h.acc.Grant(codex.ID, 12, core.GrantSession)
	if err := h.b.Release(t.Context(), h.cc, sess, lease, "queue"); err != nil {
		t.Fatal(err)
	}
	lease2, _, _, err := h.b.Claim(t.Context(), codex, sess)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.b.Reply(t.Context(), codex, sess, lease2, broker.Reply{Text: "from codex"}, 0); err != nil {
		t.Fatal(err)
	}
	if a := <-artex; !strings.Contains(a.body, "from codex") {
		t.Fatalf("ARTEX got %+v", a)
	}
	if r := lastTurn(t, h.rec, 1); r.PrincipalID != codex.ID || r.Outcome != core.OutcomeAnswered {
		t.Errorf("the turn log says %s by %q, want answered by %q", r.Outcome, r.PrincipalID, codex.ID)
	}
}

// An upstream fallback that fails after the headers are out leaves a record.
func TestFailedFallbackIsRecorded(t *testing.T) {
	h, sess, lease, artex, _ := held(t)
	h.fu.SetDefault(fakeupstream.Script{Status: http.StatusInternalServerError})
	if err := h.b.Release(t.Context(), h.cc, sess, lease, "upstream"); err != nil {
		t.Fatal(err)
	}
	if a := <-artex; a.err == nil {
		t.Errorf("ARTEX got %+v, want a broken stream", a)
	}
	if r := lastTurn(t, h.rec, 1); r.RouteKind != "upstream" || r.Outcome != core.OutcomeFailed {
		t.Errorf("turn record %s/%s, want upstream/failed", r.RouteKind, r.Outcome)
	}
}

// A reply given while ARTEX reconnects reaches its identical retry over HTTP,
// and is asked for once.
func TestReplyReachesARTEXsRetry(t *testing.T) {
	h, sess, lease, artex, hangUp := held(t)
	hangUp()
	<-artex
	lastTurn(t, h.rec, 1) // the model port noticed
	if _, err := h.b.Reply(t.Context(), h.cc, sess, lease, broker.Reply{Text: "kept answer"}, 0); err != nil {
		t.Fatal(err)
	}
	if a := ask(t.Context(), h.ts.URL, sess, agentBody); a.err != nil || !strings.Contains(a.body, "kept answer") {
		t.Fatalf("the retry got %+v, want the kept answer", a)
	}
	if r := lastTurn(t, h.rec, 2); r.Outcome != core.OutcomeAnswered || r.PrincipalID != h.cc.ID {
		t.Errorf("the retry is recorded as %s by %q", r.Outcome, r.PrincipalID)
	}
}

// When a newer request replaces a turn that waits for an agent, the older
// connection breaks off; an empty 200 would read as an answer.
func TestReplacedTurnIsNotAnEmptyAnswer(t *testing.T) {
	h := newMP(t, "wait")
	first := askLater(t.Context(), h.ts.URL, "exp12-planner", agentBody)
	lastOffered := func() bool {
		h.acc.Grant(h.cc.ID, 12, core.GrantSession)
		sums, _ := h.b.Next(t.Context(), h.cc, broker.Filter{}, time.Second)
		return len(sums) == 1
	}
	if !lastOffered() {
		t.Fatal("the first turn is not offered")
	}
	ctx, cancel := context.WithCancel(t.Context())
	second := askLater(ctx, h.ts.URL, "exp12-planner", strings.Replace(agentBody, `"x"`, `"y"`, 1))
	if a := <-first; a.err == nil {
		t.Errorf("the replaced request got %+v, want a broken connection", a)
	}
	cancel()
	<-second
}

// A role re-routed to the upstream frees the agent that still waits for the
// session's next turn.
func TestReroutedSessionFreesItsHolder(t *testing.T) {
	h, sess, lease, artex, _ := held(t)
	h.acc.Grant(h.cc.ID, 12, core.GrantOperator)
	call := broker.Reply{ToolCalls: []broker.ToolCall{{Name: "Bash", Arguments: "{}"}}}
	if res, err := h.b.Reply(t.Context(), h.cc, sess, lease, call, 0); err != nil || res.Kind != "running" {
		t.Fatalf("reply = %+v, %v", res, err)
	}
	<-artex
	if _, err := h.b.SetRoute(t.Context(), h.cc, 12, map[core.Role]string{core.RoleWorker: "upstream"}, ""); err != nil {
		t.Fatal(err)
	}
	if a := ask(t.Context(), h.ts.URL, sess, strings.Replace(agentBody, `"x"`, `"y"`, 1)); a.status != http.StatusOK {
		t.Fatalf("the re-routed turn got %+v", a)
	}
	res, err := h.b.Wait(t.Context(), h.cc, sess, lease, 0)
	if err != nil || res.Kind != "cancelled" || !strings.Contains(res.Reason, "upstream") {
		t.Errorf("the holder hears %q %q, %v; want cancelled: moved to the upstream", res.Kind, res.Reason, err)
	}
}

// The turn log times a turn from ARTEX's request, not from the hand-off to the
// upstream, and still names the agent that held a turn and let it go when the
// upstream answers it: that is who to ask about the delay.
func TestTurnLogKeepsTheWaitAndTheLastHolder(t *testing.T) {
	const wait = 80 * time.Millisecond
	toUpstream := func(t *testing.T, h *mpHarness) {
		t.Helper()
		h.acc.Grant(h.cc.ID, 12, core.GrantOperator)
		if _, err := h.b.SetRoute(t.Context(), h.cc, 12, map[core.Role]string{core.RoleWorker: core.RouteUpstream}, ""); err != nil {
			t.Fatal(err)
		}
	}
	check := func(t *testing.T, r core.TurnRecord, by string) {
		t.Helper()
		if d := r.EndedAt.Sub(r.StartedAt); r.RouteKind != "upstream" || r.Outcome != core.OutcomeUpstreamed || r.PrincipalID != by || d < wait {
			t.Errorf("turn record %s/%s by %q after %s; want upstream/upstreamed by %q after at least %s", r.RouteKind, r.Outcome, r.PrincipalID, d, by, wait)
		}
	}
	t.Run("never claimed", func(t *testing.T) {
		h := newMP(t, "fail")
		h.acc.Grant(h.cc.ID, 12, core.GrantSession)
		h.b.Next(t.Context(), h.cc, broker.Filter{}, 0) // present, but it claims nothing
		artex := askLater(t.Context(), h.ts.URL, "exp12-worker-i41", agentBody)
		time.Sleep(wait)
		toUpstream(t, h)
		<-artex
		check(t, lastTurn(t, h.rec, 1), "")
	})
	t.Run("never answered", func(t *testing.T) {
		h := newMP(t, "fail")
		h.acc.Grant(h.cc.ID, 12, core.GrantSession)
		h.b.Next(t.Context(), h.cc, broker.Filter{}, 0)
		artex := askLater(t.Context(), h.ts.URL, "exp12-worker-i41", agentBody)
		if a := <-artex; a.status != http.StatusServiceUnavailable {
			t.Fatalf("ARTEX got %+v, want 503 after attach_timeout", a)
		}
		if r := lastTurn(t, h.rec, 1); r.Outcome != core.OutcomeFailed || r.EndedAt.Sub(r.StartedAt) < wait {
			t.Errorf("turn record %s after %s, want failed after the wait", r.Outcome, r.EndedAt.Sub(r.StartedAt))
		}
	})
	t.Run("claimed and let go", func(t *testing.T) {
		h, sess, lease, artex, _ := held(t)
		time.Sleep(wait)
		if err := h.b.Release(t.Context(), h.cc, sess, lease, "queue"); err != nil {
			t.Fatal(err)
		}
		toUpstream(t, h)
		<-artex
		check(t, lastTurn(t, h.rec, 1), h.cc.ID)
	})
}
