// Command artex-mcp runs the MCP server that lets external agents drive ARTEX
// and serve as its LLM brain, plus the token, check and setup admin commands.
package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"artex-mcp/internal/artexapi"
	"artex-mcp/internal/artexdb"
	"artex-mcp/internal/auth"
	"artex-mcp/internal/broker"
	"artex-mcp/internal/config"
	"artex-mcp/internal/core"
	"artex-mcp/internal/mcpserver"
	"artex-mcp/internal/modelport"
	"artex-mcp/internal/status"
	"artex-mcp/internal/turnlog"
)

// version is overridable at build time with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	cmd, args := os.Args[1], os.Args[2:]
	var err error
	switch cmd {
	case "serve":
		err = runServe(args)
	case "token":
		err = runToken(args)
	case "check":
		err = runCheck(args)
	case "setup":
		err = runSetup(args)
	case "skill":
		err = runSkill(args)
	case "version", "-version", "--version":
		fmt.Println("artex-mcp", version)
	case "help", "-h", "--help":
		usage()
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n", cmd)
		usage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "artex-mcp:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprint(os.Stderr, `artex-mcp — MCP control and brain port for ARTEX

Usage:
  artex-mcp serve   --config <file>
  artex-mcp token   add|list|revoke|grant|ungrant [flags]
  artex-mcp check   --config <file>
  artex-mcp setup   preview|apply|rollback|verify [flags]
  artex-mcp skill   install|uninstall|export [flags]
  artex-mcp version

Run a command with -h for its flags.
`)
}

// newLogger builds the JSON slog logger. The libraries log with allowlisted
// fields only (no secrets, bodies, arguments or tokens); this just sets level
// and format.
func newLogger(level slog.Level) *slog.Logger {
	return slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
}

// serveStack holds everything serve wires up, for orderly shutdown.
type serveStack struct {
	cfg   *config.Config
	log   *slog.Logger
	store *turnlog.Store
	pol   *auth.Policy
	api   *artexapi.Client
	db    *artexdb.DB // may be nil
	brk   *broker.Broker
	mcp   *mcpserver.Server
	mp    *modelport.Server
}

func runServe(args []string) error {
	fs := newFlagSet("serve")
	cfgPath := fs.String("config", "", "path to the configuration file (required)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *cfgPath == "" {
		return errors.New("serve needs --config <file>")
	}
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	if err := cfg.RequireServeSecrets(); err != nil {
		return err
	}
	log := newLogger(cfg.SlogLevel())

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	st, err := buildServeStack(ctx, cfg, log)
	if err != nil {
		return err
	}

	// Both ports are bound before artex-mcp counts as started: a port that
	// cannot be bound is an error and a non-zero exit, never a clean stop.
	mpLn, err := net.Listen("tcp", cfg.Listen.Model)
	if err != nil {
		st.shutdown()
		return fmt.Errorf("model port: %w", err)
	}
	mcpLn, err := net.Listen("tcp", cfg.Listen.MCP)
	if err != nil {
		mpLn.Close()
		st.shutdown()
		return fmt.Errorf("mcp port: %w", err)
	}

	go st.pol.Run(ctx)
	go st.store.Run(ctx)
	log.Info("artex-mcp started", "version", version, "model_port", mpLn.Addr().String(), "mcp", mcpLn.Addr().String(),
		"db", st.db != nil, "sql_enabled", cfg.Review.SQLEnabled)

	err = serveUntil(ctx, log,
		// Model port: the OpenAI-compatible endpoint ARTEX's profiles call. Never published.
		port{name: "model-port", handler: st.mp.Routes(), ln: mpLn},
		// MCP port: the control + brain surface for agents, plus /status.
		port{name: "mcp", handler: st.mcp.Handler(), ln: mcpLn},
	)
	stop()
	st.shutdown()
	return err
}

// port is one HTTP port serve runs, on a listener it has already bound.
type port struct {
	name    string
	handler http.Handler
	ln      net.Listener
}

// shutdownGrace bounds the graceful shutdown of the HTTP servers.
const shutdownGrace = 10 * time.Second

// serveUntil serves every port until ctx ends, which is a clean stop (nil),
// or until one of them stops serving on its own, which is a failure: its
// error is returned. Either way every server is shut down gracefully first.
// Requests see ctx as their base context, so its end also ends long polls.
func serveUntil(ctx context.Context, log *slog.Logger, ports ...port) error {
	errc := make(chan error, len(ports))
	servers := make([]*http.Server, len(ports))
	for i, p := range ports {
		srv := &http.Server{Handler: p.handler, BaseContext: func(net.Listener) context.Context { return ctx }}
		servers[i] = srv
		log.Info("listening", "port", p.name, "addr", p.ln.Addr().String())
		go func() {
			err := srv.Serve(p.ln) // always non-nil: ErrServerClosed once shut down
			errc <- fmt.Errorf("%s port: %w", p.name, err)
		}()
	}
	var failed error
	returned := 0 // Serve calls that have returned
	select {
	case <-ctx.Done():
		log.Info("shutting down")
	case failed = <-errc:
		returned++
		log.Error("listener failed; shutting down", "err", failed)
	}
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownGrace)
	defer cancel()
	for i, srv := range servers {
		if err := srv.Shutdown(sctx); err != nil {
			log.Warn("shutdown", "port", ports[i].name, "err", err)
		}
	}
	// Shutdown closes only the listeners its Serve call has already taken
	// over, and a port that failed at once can stop the others before their
	// goroutines reach Serve. Close every listener here, so that no port
	// accepts once serveUntil returns, and wait for every Serve to return.
	for _, p := range ports {
		_ = p.ln.Close()
	}
	for ; returned < len(ports); returned++ {
		<-errc
	}
	return failed
}

// buildServeStack wires config → turnlog → auth → ARTEX API → read-only DB →
// broker → model port → MCP server (plan §9.1).
func buildServeStack(ctx context.Context, cfg *config.Config, log *slog.Logger) (*serveStack, error) {
	st := &serveStack{cfg: cfg, log: log}

	store, err := turnlog.Open(ctx, cfg.Turnlog.Path, turnlog.Options{Retention: cfg.Turnlog.Retention.D(), Logger: log})
	if err != nil {
		return nil, fmt.Errorf("open turn log: %w", err)
	}
	st.store = store

	pol, err := auth.Open(ctx, cfg.TokensFile, store, auth.Options{Logger: log})
	if err != nil {
		return nil, fmt.Errorf("open tokens: %w", err)
	}
	st.pol = pol

	api, err := artexapi.New(artexapi.Options{
		BaseURL:  cfg.Artex.URL,
		Username: cfg.Artex.Username,
		Password: cfg.Artex.Password,
		Logger:   log,
	})
	if err != nil {
		return nil, fmt.Errorf("build ARTEX client: %w", err)
	}
	st.api = api

	// Resolver: the read-only database when configured, otherwise the API.
	var resolver core.TaskResolver = api
	if cfg.Artex.RODSN.IsSet() {
		db, err := artexdb.Open(ctx, cfg.Artex.RODSN, artexdb.Options{Logger: log})
		if err != nil {
			return nil, fmt.Errorf("open read-only database: %w", err)
		}
		st.db = db
		resolver = db
	}

	brk := broker.New(pol, resolver, store, store, broker.Options{
		LeaseTTL:        cfg.Brain.LeaseTTL.D(),
		MaxWait:         cfg.Brain.MaxWait.D(),
		OrphanGrace:     cfg.Brain.OrphanGrace.D(),
		AttachWindow:    cfg.Routing.AttachWindow.D(),
		AttachTimeout:   cfg.Routing.AttachTimeout.D(),
		HeaderDeadline:  cfg.ModelPort.HeaderDeadline.D(),
		ViewChars:       cfg.Brain.ViewChars,
		DefaultOnAbsent: cfg.Routing.OnAbsent,
		Logger:          log,
	})
	if err := brk.Load(ctx); err != nil {
		return nil, fmt.Errorf("load routes: %w", err)
	}
	st.brk = brk

	agentLabels := func() []string {
		ps := pol.Principals()
		out := make([]string, 0, len(ps))
		for _, p := range ps {
			out = append(out, p.Label)
		}
		return out
	}

	st.mp = modelport.New(brk, resolver, pol, store, modelport.Options{
		ModelPortKey: cfg.ModelPort.APIKey.Value(),
		Upstream: modelport.UpstreamConfig{
			BaseURL: cfg.Upstream.BaseURL,
			APIKey:  cfg.Upstream.APIKey.Value(),
			Model:   cfg.Upstream.Model,
		},
		AgentRoles:      cfg.Routing.AgentRoles,
		DefaultOnAbsent: cfg.Routing.OnAbsent,
		KeepAlive:       cfg.ModelPort.Keepalive.D(),
		AgentLabels:     agentLabels,
		Logger:          log,
	})

	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, fmt.Errorf("generate events key: %w", err)
	}

	mcpSrv, err := mcpserver.New(mcpserver.Deps{
		Access:   pol,
		Recorder: store,
		Resolver: resolver,
		Broker:   brk,
		API:      api,
		DB:       st.db,
		Profiles: api, // *artexapi.Client implements ProfileModeler
		Health:   healthProbe(api, st.db, cfg),
		Audit:    store,
		Version:  version,
	}, mcpserver.Options{Config: cfg, Logger: log, EventsKey: key})
	if err != nil {
		return nil, fmt.Errorf("build MCP server: %w", err)
	}
	st.mcp = mcpSrv
	return st, nil
}

// healthProbe reports reachability for the /status page without leaking
// secrets. The read-only database is checked live, by a ping that waits at
// most a second and is reused for 15 seconds (status.DBProbe).
func healthProbe(api *artexapi.Client, db *artexdb.DB, cfg *config.Config) mcpserver.HealthFunc {
	var dbp *status.DBProbe
	if db != nil {
		dbp = &status.DBProbe{Ping: db.Ping}
	}
	return func(ctx context.Context) status.Health {
		h := status.Health{DBConfigured: db != nil, UpstreamNote: shortURL(cfg.Upstream.BaseURL)}
		cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if _, err := api.ListTasks(cctx, 0); err != nil {
			h.ArtexOK, h.ArtexNote = false, artexStatusNote(err)
		} else {
			h.ArtexOK = true
		}
		if dbp != nil {
			c := dbp.Check(ctx)
			h.DBOK, h.DBNote, h.DBCheckedAt = c.OK, c.Note, c.At
		}
		return h
	}
}

// shutdown closes what buildServeStack opened, once the HTTP servers are
// down (or were never started).
func (st *serveStack) shutdown() {
	sctx, cancel := context.WithTimeout(context.Background(), shutdownGrace)
	defer cancel()
	if st.brk != nil {
		st.brk.Close()
	}
	if st.api != nil {
		st.api.Close(sctx) // logs out of ARTEX
	}
	if st.db != nil {
		st.db.Close()
	}
	if st.store != nil {
		st.store.Close()
	}
	st.log.Info("stopped")
}
