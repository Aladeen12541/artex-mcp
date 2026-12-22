// Package mcpserver is artex-mcp's MCP surface: the stateless streamable-HTTP
// endpoint at POST /mcp, the status endpoints on the same port, and the plan
// §7 tools and §19.3 prompts. Authorization (plan §6.12) runs on every call —
// the task is resolved server-side, the grant is checked before any side
// effect and again after a wait, and each decision is recorded through
// core.Recorder with enumerated outcome codes only (plan §6.8).
//
// The HTTP chain answers a missing or malformed bearer with 400 and a foreign
// Origin with 403 (never 401, which Claude Code treats as OAuth); the verifier
// maps unknown tokens through auth.ErrOAuth, which the SDK turns into 400.
package mcpserver

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"artex-mcp/internal/artexapi"
	"artex-mcp/internal/artexdb"
	"artex-mcp/internal/broker"
	"artex-mcp/internal/config"
	"artex-mcp/internal/core"
	"artex-mcp/internal/events"
	"artex-mcp/internal/review"
	"artex-mcp/internal/status"
	"artex-mcp/internal/turnlog"
)

// ProfileModeler returns the model string of each ARTEX LLM profile, so
// artex_task_create can enforce the profile rule (plan §6.12). internal/artexapi
// provides it (C2's ProfileModels helper); when it is unavailable, assigning a
// profile at creation is refused.
type ProfileModeler interface {
	ProfileModels(ctx context.Context) (map[int64]string, error)
}

// HealthFunc reports upstream/ARTEX/DB reachability for the status page.
type HealthFunc func(ctx context.Context) status.Health

// AuditReader reads the turn log for the status page. internal/turnlog's Store
// implements it; nil omits the audit section.
type AuditReader interface {
	Summary(ctx context.Context) (turnlog.Summary, error)
	TaskStats(ctx context.Context, taskID int64) (turnlog.TaskStats, error)
}

// Deps are the runtime dependencies of the MCP surface.
type Deps struct {
	Access   core.Access
	Recorder core.Recorder
	Resolver core.TaskResolver
	Broker   *broker.Broker
	API      *artexapi.Client
	DB       *artexdb.DB    // optional; nil disables the graph/SQL-backed paths
	Profiles ProfileModeler // optional; nil refuses profile assignment at creation
	Health   HealthFunc     // optional
	Audit    AuditReader    // optional; the turn log, for the status page
	Version  string
}

// Options tune the server.
type Options struct {
	Config *config.Config
	Logger *slog.Logger
	Now    func() time.Time
	// EventsKey overrides the events HMAC key (tests); nil means a random
	// per-process key.
	EventsKey []byte
}

// Server holds the MCP server and HTTP wiring.
type Server struct {
	deps   Deps
	cfg    *config.Config
	log    *slog.Logger
	now    func() time.Time
	mcp    *mcp.Server
	events *events.Engine
	review *review.Engine
	tools  map[string]bool // the registered tools, for the refusal audit
}

// New builds the MCP server, registers tools and prompts, and returns it.
func New(deps Deps, opts Options) (*Server, error) {
	if opts.Config == nil {
		return nil, fmt.Errorf("mcpserver: a config is required")
	}
	if deps.Access == nil || deps.Broker == nil || deps.API == nil || deps.Resolver == nil {
		return nil, fmt.Errorf("mcpserver: access, resolver, broker and API are required")
	}
	s := &Server{
		deps: deps,
		cfg:  opts.Config,
		log:  opts.Logger,
		now:  opts.Now,
	}
	if s.log == nil {
		s.log = slog.New(slog.DiscardHandler)
	}
	if s.now == nil {
		s.now = time.Now
	}
	s.events = events.New(events.Options{Key: opts.EventsKey, MaxWait: s.maxWait(), Now: s.now})
	s.review = review.New()

	srv := mcp.NewServer(&mcp.Implementation{Name: "artex-mcp", Version: deps.Version}, &mcp.ServerOptions{
		Instructions: Instructions,
		Logger:       s.log,
	})
	s.mcp = srv
	srv.AddReceivingMiddleware(s.auditRefusals)
	s.registerTools(srv)
	s.registerPrompts(srv)
	return s, nil
}

// maxWait is the cap applied to every wait_s, from config (plan §7, ≤40s).
func (s *Server) maxWait() time.Duration {
	if d := s.cfg.Brain.MaxWait.D(); d > 0 {
		return d
	}
	return 40 * time.Second
}

// viewCap bounds a single tool result's characters.
func (s *Server) viewCap() int {
	if n := s.cfg.Brain.ViewChars; n > 0 {
		return n
	}
	return 20000
}

// Handler returns the fully wrapped HTTP handler for the MCP port: Origin
// allowlist (403) → bearer pre-check (400) → RequireBearerToken → mux of /mcp,
// /status and /status.json.
func (s *Server) Handler() http.Handler {
	streamable := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s.mcp }, &mcp.StreamableHTTPOptions{
		Stateless:                    true,
		MaxRequestBodyBytes:          4 << 20,
		PropagateRequestCancellation: true,
	})
	mux := http.NewServeMux()
	mux.Handle("/mcp", streamable)
	mux.HandleFunc("/status", s.handleStatusHTML)
	mux.HandleFunc("/status.json", s.handleStatusJSON)

	var h http.Handler = mux
	h = auth.RequireBearerToken(s.verifyToken, &auth.RequireBearerTokenOptions{AllowMissingExpiration: true})(h)
	h = s.bearerPreCheck(h)
	h = s.originGuard(h)
	return h
}

// verifyToken maps a bearer token to its principal. An unknown token is wrapped
// in auth.ErrOAuth so the SDK answers 400, never 401 (plan §6.12).
func (s *Server) verifyToken(ctx context.Context, token string, _ *http.Request) (*auth.TokenInfo, error) {
	p, ok := s.deps.Access.Authenticate(token)
	if !ok {
		return nil, fmt.Errorf("%w: unknown token", auth.ErrOAuth)
	}
	return &auth.TokenInfo{UserID: p.ID}, nil
}

// originGuard answers 403 for any Origin header outside the allowlist. A
// request without an Origin header is not affected (plan decision 1).
func (s *Server) originGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if o := r.Header.Get("Origin"); o != "" && !s.cfg.MCP.AllowsOrigin(o) {
			http.Error(w, "forbidden origin", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// bearerPreCheck answers 400 for a missing or malformed Authorization header,
// before RequireBearerToken (which would answer 401). A well-formed bearer is
// passed through; the verifier rejects an unknown one with 400.
func (s *Server) bearerPreCheck(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := r.Header.Get("Authorization")
		const pfx = "Bearer "
		if len(h) <= len(pfx) || !equalFold(h[:len(pfx)], pfx) || hasBadToken(h[len(pfx):]) {
			http.Error(w, "a Bearer token is required", http.StatusBadRequest)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func equalFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		ca, cb := a[i], b[i]
		if 'A' <= ca && ca <= 'Z' {
			ca += 'a' - 'A'
		}
		if 'A' <= cb && cb <= 'Z' {
			cb += 'a' - 'A'
		}
		if ca != cb {
			return false
		}
	}
	return true
}

// hasBadToken reports an empty token or one with spaces/control characters.
func hasBadToken(tok string) bool {
	if tok == "" {
		return true
	}
	for _, r := range tok {
		if r == ' ' || r == '\t' || r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}
