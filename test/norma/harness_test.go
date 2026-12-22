package norma

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"

	"artex-mcp/internal/broker"
	"artex-mcp/internal/core"
	"artex-mcp/internal/modelport"
	"artex-mcp/test/fakes"
	"artex-mcp/test/fakeupstream"
)

const (
	modelPortKey = "MODEL-PORT-KEY"
	workerSess   = "exp12-worker-i41"
	agentLabel   = "claude-code"
	agentModel   = "agent:claude-code"
	taskID       = 12
)

// harness wires a broker, a model-port httptest server, a scripted upstream and
// a single agent principal, exactly as the Norma contract tests drive them.
type harness struct {
	t   *testing.T
	ts  *httptest.Server
	b   *broker.Broker
	acc *fakes.Access
	fu  *fakeupstream.Server
	p   core.Principal
}

func newHarness(t *testing.T, onAbsent string) *harness {
	t.Helper()
	acc := fakes.NewAccess()
	p := core.Principal{ID: "p_cc", Label: agentLabel, CreateTasks: true}
	acc.AddPrincipal(p, "tok")
	acc.Grant(p.ID, taskID, core.GrantSession, core.GrantReview, core.GrantOperator)

	fu := fakeupstream.New()
	t.Cleanup(fu.Close)

	b := broker.New(acc, fakes.NewResolver(), fakes.NewRouteStore(), fakes.NewRecorder(), broker.Options{
		AttachWindow:    30 * time.Second,
		AttachTimeout:   2 * time.Second,
		OrphanGrace:     50 * time.Millisecond,
		LeaseTTL:        10 * time.Second,
		JanitorInterval: 10 * time.Millisecond,
		EndedGrace:      80 * time.Millisecond,
		HeaderDeadline:  3 * time.Second,
	})
	t.Cleanup(b.Close)

	srv := modelport.New(b, fakes.NewResolver(), acc, fakes.NewRecorder(), modelport.Options{
		ModelPortKey: modelPortKey,
		Upstream:     modelport.UpstreamConfig{BaseURL: fu.URL() + "/v1", APIKey: "UP-KEY", Model: "synthetic", HTTPClient: fu.Client()},
		AgentRoles: map[core.Role]string{
			core.RoleGoals: "agent", core.RolePlanner: "agent", core.RoleWorker: "agent",
			core.RoleMainAgent: "agent", core.RoleCompactor: "upstream", core.RoleBtw: "upstream",
		},
		DefaultOnAbsent: onAbsent,
		KeepAlive:       15 * time.Millisecond,
		AgentLabels:     func() []string { return []string{agentLabel} },
	})
	ts := httptest.NewServer(srv.Routes())
	t.Cleanup(ts.Close)

	return &harness{t: t, ts: ts, b: b, acc: acc, fu: fu, p: p}
}

// attach records a brain_next poll so the model port treats the agent as present.
func (h *harness) attach() { _, _ = h.b.Next(context.Background(), h.p, broker.Filter{}, 0) }

// sessionRT sets X-Artex-Session on every request, as ARTEX's transport does.
type sessionRT struct {
	base    http.RoundTripper
	session string
}

func (rt sessionRT) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("X-Artex-Session", rt.session)
	return rt.base.RoundTrip(r)
}

// idleConn resets a read deadline on every Read — ARTEX's reset-on-read stream
// idle semantics. A gap longer than idle fails the read; keep-alives reset it.
type idleConn struct {
	net.Conn
	idle time.Duration
}

func (c *idleConn) Read(p []byte) (int, error) {
	_ = c.Conn.SetReadDeadline(time.Now().Add(c.idle))
	return c.Conn.Read(p)
}

func (h *harness) provider(t *testing.T, sessionID, model string) llm.Provider {
	return h.providerWith(t, sessionID, model, http.DefaultTransport)
}

func (h *harness) providerIdle(t *testing.T, sessionID, model string, idle time.Duration) llm.Provider {
	d := &net.Dialer{}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.DisableKeepAlives = true
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := d.DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return &idleConn{Conn: c, idle: idle}, nil
	}
	return h.providerWith(t, sessionID, model, tr)
}

func (h *harness) providerWith(t *testing.T, sessionID, model string, base http.RoundTripper) llm.Provider {
	t.Helper()
	cfg := llm.Config{
		Format:                llm.FormatOpenAI,
		BaseURL:               h.ts.URL + "/v1",
		APIKey:                modelPortKey,
		Model:                 model,
		HTTPClient:            &http.Client{Transport: sessionRT{base: base, session: sessionID}},
		MaxRetries:            2,
		RetryInterval:         10 * time.Millisecond,
		EmptyResponseRetries:  1,
		EmptyResponseInterval: 10 * time.Millisecond,
	}
	prov, err := llm.NewProvider(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return prov
}

// served is the outcome of a scripted agent turn loop.
type served struct {
	views []string // claim view, then each delta view
	err   error
}

// startAgent claims the next claimable session and sends replies in order,
// delaying the first reply by delay. It records the claim and each delta view.
func (h *harness) startAgent(ctx context.Context, replies []broker.Reply, delay time.Duration) <-chan served {
	ch := make(chan served, 1)
	go func() {
		var sv served
		sess, err := h.waitClaimable(ctx)
		if err != nil {
			sv.err = err
			ch <- sv
			return
		}
		lease, _, view, err := h.b.Claim(ctx, h.p, sess)
		if err != nil {
			sv.err = err
			ch <- sv
			return
		}
		sv.views = append(sv.views, view)
		for i, rep := range replies {
			if i == 0 && delay > 0 {
				time.Sleep(delay)
			}
			wr, err := h.b.Reply(ctx, h.p, sess, lease, rep, 2*time.Second)
			if err != nil {
				sv.err = err
				ch <- sv
				return
			}
			if wr.Kind == "delta" {
				sv.views = append(sv.views, wr.Text)
			}
			if wr.Kind == "cancelled" {
				break
			}
		}
		ch <- sv
	}()
	return ch
}

func (h *harness) waitClaimable(ctx context.Context) (string, error) {
	for {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		default:
		}
		sums, err := h.b.Next(ctx, h.p, broker.Filter{}, 500*time.Millisecond)
		if err != nil {
			return "", err
		}
		if len(sums) > 0 {
			return sums[0].Session, nil
		}
	}
}

// drain runs a Norma stream to completion, returning the accumulated message,
// stop reason, usage and any error.
func drain(ctx context.Context, prov llm.Provider, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	acc := llm.NewAccumulator()
	var streamErr error
	for ev, err := range prov.Stream(ctx, req) {
		if err != nil {
			streamErr = err
			break
		}
		acc.Add(ev)
	}
	return acc.Message(), acc.StopReason, acc.Usage, streamErr
}

func twoTools() []llm.ToolSchema {
	return []llm.ToolSchema{
		{Name: "Bash", Description: "run", InputSchema: map[string]any{"type": "object"}},
		{Name: "Read", Description: "read", InputSchema: map[string]any{"type": "object"}},
	}
}
