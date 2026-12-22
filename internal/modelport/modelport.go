// Package modelport serves ARTEX's OpenAI-compatible "model port":
// POST /v1/chat/completions and GET /v1/models. It checks the model-port bearer
// key, resolves each request to a route (BUILD-SPEC §6.1–6.2), and either passes
// the request through to the upstream provider, answers a connection test
// locally, or registers an agent turn with the broker and streams the agent's
// reply with the header-commit policy of plan §6.2. Part C wires config into
// Options.
package modelport

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"artex-mcp/internal/broker"
	"artex-mcp/internal/core"
	"artex-mcp/internal/oai"
	"artex-mcp/internal/session"
	"artex-mcp/internal/upstream"
)

const maxBody = 64 << 20 // 64 MiB

// UpstreamConfig is the one configured upstream provider.
type UpstreamConfig struct {
	BaseURL    string
	APIKey     string
	Model      string
	HTTPClient *http.Client
}

// Options configures the model port. Durations default sensibly when zero.
type Options struct {
	ModelPortKey    string
	Upstream        UpstreamConfig
	AgentRoles      map[core.Role]string // role → "agent" | "upstream"
	DefaultOnAbsent string               // upstream | wait | fail
	KeepAlive       time.Duration        // default 15s
	AgentLabels     func() []string      // labels advertised by GET /v1/models
	Logger          *slog.Logger
	Now             func() time.Time
}

// Server is the model-port HTTP handler set.
type Server struct {
	opts     Options
	broker   *broker.Broker
	resolver core.TaskResolver
	access   core.Access
	rec      core.Recorder
	up       *upstream.Client
}

// New builds a model-port Server.
func New(b *broker.Broker, resolver core.TaskResolver, access core.Access, rec core.Recorder, opts Options) *Server {
	if opts.KeepAlive == 0 {
		opts.KeepAlive = 15 * time.Second
	}
	if opts.DefaultOnAbsent == "" {
		opts.DefaultOnAbsent = core.AbsentFail
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	return &Server{
		opts:     opts,
		broker:   b,
		resolver: resolver,
		access:   access,
		rec:      rec,
		up: upstream.New(upstream.Options{
			BaseURL:    opts.Upstream.BaseURL,
			APIKey:     opts.Upstream.APIKey,
			Model:      opts.Upstream.Model,
			HTTPClient: opts.Upstream.HTTPClient,
		}),
	}
}

// Routes returns an http.Handler mounting the two model-port endpoints.
func (s *Server) Routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/chat/completions", s.ChatCompletions)
	mux.HandleFunc("/v1/models", s.Models)
	return mux
}

func (s *Server) now() time.Time { return s.opts.Now() }

// Models answers GET /v1/models with agent, agent:<label> for known labels, and
// upstream.
func (s *Server) Models(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !s.authOK(r) {
		writeError(w, http.StatusUnauthorized, "artex-mcp: invalid model-port key", "authentication_error")
		return
	}
	type model struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		Created int64  `json:"created"`
		OwnedBy string `json:"owned_by"`
	}
	now := s.now().Unix()
	data := []model{{ID: core.RouteAgent, Object: "model", Created: now, OwnedBy: "artex-mcp"}}
	if s.opts.AgentLabels != nil {
		for _, l := range s.opts.AgentLabels() {
			data = append(data, model{ID: core.RouteAgentPrefix + l, Object: "model", Created: now, OwnedBy: "artex-mcp"})
		}
	}
	data = append(data, model{ID: core.RouteUpstream, Object: "model", Created: now, OwnedBy: "artex-mcp"})
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": data})
}

// ChatCompletions answers POST /v1/chat/completions.
func (s *Server) ChatCompletions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !s.authOK(r) {
		writeError(w, http.StatusUnauthorized, "artex-mcp: invalid model-port key", "authentication_error")
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBody))
	if err != nil {
		writeError(w, http.StatusBadRequest, "artex-mcp: cannot read request body", "invalid_request_error")
		return
	}
	req, err := oai.DecodeRequest(body)
	if err != nil {
		writeError(w, http.StatusBadRequest, "artex-mcp: cannot decode request", "invalid_request_error")
		return
	}
	parsed := session.Parse(r.Header.Get("X-Artex-Session"))
	ctx := r.Context()
	dec := s.decide(ctx, parsed, req.Model)

	switch dec.kind {
	case kUpstream:
		s.serveUpstream(w, r, parsed, body, dec.taskID)
	case kLocal:
		s.serveLocal(w, r, parsed, req)
	case kFail503:
		s.fail503(w, parsed, dec, s.now())
	case kAgent:
		s.serveAgent(w, r, parsed, dec, body, req)
	}
}

func (s *Server) authOK(r *http.Request) bool {
	const pfx = "Bearer "
	h := r.Header.Get("Authorization")
	if !strings.HasPrefix(h, pfx) {
		return false
	}
	got := h[len(pfx):]
	return subtle.ConstantTimeCompare([]byte(got), []byte(s.opts.ModelPortKey)) == 1
}

// --- Route resolution ------------------------------------------------------

type routeKind int

const (
	kUpstream routeKind = iota
	kLocal
	kFail503
	kAgent
)

type decision struct {
	kind      routeKind
	route     string // agent | agent:<label>
	taskID    int64
	onAbsent  string
	base      string // the route without a brain_route override; "" if that would be refused
	principal string // agent:<label> routes: the label's principal ID
	reason    string // kFail503: the error message ("" = no agent for the task and role)
}

// decide resolves a request to a route (BUILD-SPEC §6.1-6.2). An agent route
// needs a task: an agent model on a session that is not bound to a task
// (conv-…, a missing or unrecognised X-Artex-Session) is refused with 503,
// like an exp<E>-… session whose task cannot be resolved, and so is an
// agent:<label> route whose label names no principal. Task-bound roles whose
// routing.agent_roles entry says upstream (compactor and btw by default) pass
// through to the upstream whatever the model, and so does every turn of a
// session that brain_release(to=upstream) pinned to the upstream.
func (s *Server) decide(ctx context.Context, parsed session.ID, model string) decision {
	role := parsed.Role

	if role == core.RoleConnTest {
		if isAgentModel(model) {
			return decision{kind: kLocal}
		}
		return decision{kind: kUpstream}
	}

	var taskID int64
	var taskOK bool
	if parsed.TaskBound() && parsed.ExplorationID > 0 && s.resolver != nil {
		tid, ok, err := s.resolver.TaskForExploration(ctx, parsed.ExplorationID)
		switch {
		case err != nil:
			s.opts.Logger.Warn("cannot resolve the task of a session", "session", parsed.Raw, "err", err)
		case ok:
			taskID, taskOK = tid, true
		}
	}

	// A session an agent released to the upstream stays there.
	if parsed.TaskBound() && s.broker.Pinned(parsed.Raw) {
		return decision{kind: kUpstream, taskID: taskID}
	}

	route := ""
	onAbsent := s.opts.DefaultOnAbsent
	if taskOK {
		if r, oa, ok := s.broker.RouteFor(taskID, role); ok {
			if r != "" {
				route = r
			}
			if oa != "" {
				onAbsent = oa
			}
		}
	}
	base := core.RouteUpstream
	if isAgentModel(model) {
		switch {
		case !parsed.TaskBound():
			return decision{kind: kFail503, reason: "artex-mcp: no agent for a session that is not bound to a task"}
		case s.opts.AgentRoles[role] == core.RouteAgent:
			base = model
		}
	}
	if route == "" {
		route = base
	}
	if route == core.RouteUpstream {
		// The task, when known, goes into the turn log (0 otherwise).
		return decision{kind: kUpstream, taskID: taskID}
	}
	if !taskOK {
		return decision{kind: kFail503}
	}
	dec := decision{kind: kAgent, route: route, taskID: taskID, onAbsent: onAbsent, base: base}
	if strings.HasPrefix(route, core.RouteAgentPrefix) {
		label := labelOf(route)
		pr, ok := s.access.PrincipalByLabel(label)
		if label == "" || !ok {
			return decision{kind: kFail503, taskID: taskID, reason: "artex-mcp: unknown agent label " + label}
		}
		dec.principal = pr.ID
	}
	return dec
}

func isAgentModel(model string) bool {
	return model == core.RouteAgent || strings.HasPrefix(model, core.RouteAgentPrefix)
}

func labelOf(route string) string {
	if strings.HasPrefix(route, core.RouteAgentPrefix) {
		return route[len(core.RouteAgentPrefix):]
	}
	return ""
}

// --- Serving ---------------------------------------------------------------

// serveUpstream passes the request through; taskID is the turn's task when
// it is known (any task-bound session), 0 otherwise.
func (s *Server) serveUpstream(w http.ResponseWriter, r *http.Request, parsed session.ID, body []byte, taskID int64) {
	if parsed.TaskBound() {
		s.broker.NoteUpstream(parsed.Raw)
	}
	s.passthrough(w, r, body, core.TurnRecord{TaskID: taskID, SessionID: parsed.Raw, StartedAt: s.now()})
}

// passthrough answers with the upstream's response and records the turn. When
// the upstream gives no answer ARTEX gets a 502, and when its answer breaks off
// the connection is aborted: either way ARTEX retries or fails over instead of
// taking an empty or half answer for a complete one. rec says whose turn it is
// and when ARTEX sent it.
func (s *Server) passthrough(w http.ResponseWriter, r *http.Request, body []byte, rec core.TurnRecord) {
	rec.RouteKind = "upstream"
	res, err := s.up.Passthrough(r.Context(), w, r, body)
	rec.EndedAt = s.now()
	rec.Outcome = upstreamOutcome(r.Context(), res, err)
	rec.PromptTokens, rec.CompletionTokens = res.Usage.PromptTokens, res.Usage.CompletionTokens
	s.record(r, rec)
	if err == nil {
		return
	}
	if r.Context().Err() == nil {
		s.opts.Logger.Warn("upstream turn failed", "session", rec.SessionID, "status", res.Status, "err", err)
	}
	if res.Started {
		panic(http.ErrAbortHandler)
	}
	writeError(w, http.StatusBadGateway, "artex-mcp: no complete answer from the upstream provider", "upstream_error")
}

// upstreamOutcome classifies a turn sent to the upstream: only an answer
// counts as served, not a provider's refusal or an answer cut short.
func upstreamOutcome(ctx context.Context, res upstream.Result, err error) string {
	switch {
	case err != nil && ctx.Err() != nil:
		return core.OutcomeAborted // ARTEX went away
	case err != nil || res.Status >= http.StatusBadRequest:
		return core.OutcomeFailed
	default:
		return core.OutcomeUpstreamed
	}
}

func (s *Server) serveLocal(w http.ResponseWriter, r *http.Request, parsed session.ID, req *oai.Request) {
	started := s.now()
	const msg = "artex-mcp: connection OK"
	if req.Stream {
		setSSEHeaders(w)
		w.WriteHeader(http.StatusOK)
		flush(w)
		sw := oai.NewStreamWriter(w, req.Model)
		_ = sw.Content(msg)
		_ = sw.Finish("stop")
		_ = sw.UsageChunk(oai.Usage{PromptTokens: 0, CompletionTokens: oai.EstimateTokens(len(msg))})
		_ = sw.Done()
	} else {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = oai.WriteCompletion(w, req.Model, msg, "", nil, "stop",
			oai.Usage{CompletionTokens: oai.EstimateTokens(len(msg))})
	}
	s.record(r, core.TurnRecord{
		SessionID: parsed.Raw, RouteKind: "local",
		StartedAt: started, EndedAt: s.now(), Outcome: core.OutcomeLocal,
	})
}

// fail503 refuses a turn that no agent will answer; started is when ARTEX sent it.
func (s *Server) fail503(w http.ResponseWriter, parsed session.ID, dec decision, started time.Time) {
	msg := dec.reason
	if msg == "" {
		msg = "artex-mcp: no agent for task " + itoa(dec.taskID) + " role " + string(parsed.Role)
	}
	writeError(w, http.StatusServiceUnavailable, msg, "agent_unavailable")
	s.record(nil, core.TurnRecord{
		TaskID: dec.taskID, SessionID: parsed.Raw, RouteKind: "agent",
		StartedAt: started, EndedAt: s.now(), Outcome: core.OutcomeFailed,
	})
}

func (s *Server) serveAgent(w http.ResponseWriter, r *http.Request, parsed session.ID, dec decision, body []byte, req *oai.Request) {
	ctx := r.Context()
	// Addressed access: an agent:<label> turn grants that agent the task.
	if dec.principal != "" {
		if err := s.access.GrantAuto(ctx, dec.principal, dec.taskID, []core.Grant{core.GrantSession, core.GrantReview}, core.GrantSourceAddressed); err != nil {
			s.opts.Logger.Warn("GrantAuto failed", "err", err)
		}
	}

	started := s.now()
	pend := s.broker.Register(broker.RegisterReq{
		Session:  parsed,
		TaskID:   dec.taskID,
		Route:    dec.route,
		OnAbsent: dec.onAbsent,
		Request:  req,
		ReqHash:  hashBody(body),

		DefaultRoute:    dec.base,
		DefaultOnAbsent: s.opts.DefaultOnAbsent,
	})

	switch pend.AwaitClaim(ctx) {
	case broker.DispUpstream:
		s.passthrough(w, r, body, core.TurnRecord{TaskID: dec.taskID, SessionID: parsed.Raw, Seq: pend.Seq(), StartedAt: started})
	case broker.DispFail:
		s.fail503(w, parsed, dec, started)
	case broker.DispCancelled:
		s.record(r, core.TurnRecord{TaskID: dec.taskID, SessionID: parsed.Raw, Seq: pend.Seq(), RouteKind: "agent",
			StartedAt: started, EndedAt: s.now(), Outcome: core.OutcomeCancelled})
		// Returning would send an empty 200, which reads as an answer.
		panic(http.ErrAbortHandler)
	case broker.DispStream:
		s.streamAgent(w, r, pend, parsed, dec, body, req, started)
	}
}

// streamAgent runs the post-commit loop: commit headers, keep-alive, then stream
// the reply, copy upstream in, or abort.
func (s *Server) streamAgent(w http.ResponseWriter, r *http.Request, pend *broker.Pending, parsed session.ID, dec decision, body []byte, req *oai.Request, started time.Time) {
	// Every way out records the turn first, naming the agent that holds or
	// answered it by then: a turn can change hands while the stream is open.
	record := func(route, outcome string, u oai.Usage) {
		s.record(r, core.TurnRecord{TaskID: dec.taskID, SessionID: parsed.Raw, Seq: pend.Seq(), PrincipalID: pend.ClaimedBy(),
			RouteKind: route, StartedAt: started, EndedAt: s.now(), Outcome: outcome,
			PromptTokens: u.PromptTokens, CompletionTokens: u.CompletionTokens, UsageEstimated: outcome == core.OutcomeAnswered})
	}
	if req.Stream {
		setSSEHeaders(w)
		w.WriteHeader(http.StatusOK)
		flush(w)
		sw := oai.NewStreamWriter(w, req.Model)
		s.streamLoop(w, r, pend, body, record, sw.KeepAlive, func(reply *broker.Reply) (oai.Usage, error) {
			return streamReply(sw, reply, body)
		})
		return
	}
	// Non-streaming: commit 200 + JSON content type, keep-alive with spaces.
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	flush(w)
	keepAlive := func() error { return oai.WriteJSONKeepAlive(w) }
	s.streamLoop(w, r, pend, body, record, keepAlive, func(reply *broker.Reply) (oai.Usage, error) {
		return writeJSONReply(w, req.Model, reply, body)
	})
}

func (s *Server) streamLoop(w http.ResponseWriter, r *http.Request, pend *broker.Pending, body []byte,
	record func(route, outcome string, u oai.Usage), keepAlive func() error, onReply func(*broker.Reply) (oai.Usage, error)) {
	ctx := r.Context()
	ticker := time.NewTicker(s.opts.KeepAlive)
	defer ticker.Stop()
	// lost ends a stream ARTEX no longer reads. The turn is held for an
	// identical retry, and so is a reply that did not get through.
	lost := func() {
		record("agent", core.OutcomeAborted, oai.Usage{})
		pend.Orphan()
		panic(http.ErrAbortHandler)
	}
	for {
		select {
		case <-ctx.Done():
			lost()
		case <-ticker.C:
			if err := keepAlive(); err != nil {
				lost()
			}
		case sig := <-pend.Signals():
			switch sig.Kind {
			case broker.SigReply:
				if ctx.Err() != nil {
					lost()
				}
				usage, err := onReply(sig.Reply)
				if err != nil {
					lost()
				}
				pend.Delivered()
				record("agent", core.OutcomeAnswered, usage)
				return
			case broker.SigUpstream:
				res, err := s.up.StreamInto(ctx, w, flushFunc(w), r.Header.Get("Accept"), r.Header.Get("Content-Type"), body)
				record("upstream", upstreamOutcome(ctx, res, err), res.Usage)
				if err != nil {
					if ctx.Err() == nil {
						s.opts.Logger.Warn("upstream fallback failed after commit", "seq", pend.Seq(), "status", res.Status, "err", err)
					}
					panic(http.ErrAbortHandler)
				}
				return
			case broker.SigAbort:
				record("agent", core.OutcomeAborted, oai.Usage{})
				panic(http.ErrAbortHandler)
			}
		}
	}
}

// streamReply writes the reply as SSE chunks and returns the estimated usage.
func streamReply(sw *oai.StreamWriter, reply *broker.Reply, reqBytes []byte) (oai.Usage, error) {
	comp := 0
	if reply.Rationale != "" {
		if err := sw.Reasoning(reply.Rationale); err != nil {
			return oai.Usage{}, err
		}
		comp += len(reply.Rationale)
	}
	if reply.Text != "" {
		if err := sw.Content(reply.Text); err != nil {
			return oai.Usage{}, err
		}
		comp += len(reply.Text)
	}
	for i, c := range reply.ToolCalls {
		if err := sw.ToolCall(i, c.ID, c.Name, c.Arguments); err != nil {
			return oai.Usage{}, err
		}
		comp += len(c.Name) + len(c.Arguments)
	}
	finish := "stop"
	if len(reply.ToolCalls) > 0 {
		finish = "tool_calls"
	}
	if err := sw.Finish(finish); err != nil {
		return oai.Usage{}, err
	}
	u := oai.Usage{PromptTokens: oai.EstimateTokens(len(reqBytes)), CompletionTokens: oai.EstimateTokens(comp)}
	if err := sw.UsageChunk(u); err != nil {
		return oai.Usage{}, err
	}
	if err := sw.Done(); err != nil {
		return oai.Usage{}, err
	}
	return u, nil
}

func writeJSONReply(w io.Writer, model string, reply *broker.Reply, reqBytes []byte) (oai.Usage, error) {
	comp := len(reply.Rationale) + len(reply.Text)
	calls := make([]oai.ReplyToolCall, len(reply.ToolCalls))
	for i, c := range reply.ToolCalls {
		calls[i] = oai.ReplyToolCall{ID: c.ID, Name: c.Name, Arguments: c.Arguments}
		comp += len(c.Name) + len(c.Arguments)
	}
	finish := "stop"
	if len(reply.ToolCalls) > 0 {
		finish = "tool_calls"
	}
	u := oai.Usage{PromptTokens: oai.EstimateTokens(len(reqBytes)), CompletionTokens: oai.EstimateTokens(comp)}
	if err := oai.WriteCompletion(w, model, reply.Text, reply.Rationale, calls, finish, u); err != nil {
		return oai.Usage{}, err
	}
	return u, nil
}

func (s *Server) record(r *http.Request, rec core.TurnRecord) {
	if s.rec == nil {
		return
	}
	ctx := context.Background()
	if r != nil {
		ctx = context.WithoutCancel(r.Context())
	}
	if err := s.rec.RecordTurn(ctx, rec); err != nil {
		s.opts.Logger.Warn("RecordTurn failed", "err", err)
	}
}

// --- helpers ---------------------------------------------------------------

func setSSEHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
}

func flush(w http.ResponseWriter) {
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

func flushFunc(w http.ResponseWriter) func() {
	if f, ok := w.(http.Flusher); ok {
		return f.Flush
	}
	return nil
}

func writeError(w http.ResponseWriter, status int, message, typ string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{"message": message, "type": typ},
	})
}

func hashBody(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func itoa(n int64) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
