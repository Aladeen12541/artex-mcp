// Package artexdb reads ARTEX's database through the read-only role
// artex_brain_ro and its brain_ro views (deploy/sql/brain_ro.sql). It
// implements core.TaskResolver and offers curated per-task queries; every
// query filters by the caller's task. Setup helpers (setup.go) take an
// administrator DSN to create the service user and the read-only role.
package artexdb

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"artex-mcp/internal/config"
	"artex-mcp/internal/core"
)

// Options tunes a DB. The zero value is usable.
type Options struct {
	MaxConns int           // default 3 (the role allows 4 connections)
	MaxIdle  time.Duration // close idle connections older than this; default 5m
	Logger   *slog.Logger  // default slog.Default()
}

// DB is the read-only connection to ARTEX's database.
type DB struct {
	pool *pool[*pgx.Conn]
	log  *slog.Logger

	mu    sync.RWMutex
	tasks map[int64]int64 // exploration id → task id
}

var _ core.TaskResolver = (*DB)(nil)

// maxCached bounds the resolver cache; it is cleared when full.
const maxCached = 4096

// Open connects with dsn (the read-only role), forces read-only sessions and
// checks that the brain_ro views exist and that the role cannot read ARTEX's
// tables directly, so a DSN for a privileged user is refused.
func Open(ctx context.Context, dsn config.Secret, o Options) (*DB, error) {
	cfg, err := pgx.ParseConfig(dsn.Value())
	if err != nil {
		return nil, errors.New("artexdb: the read-only DSN does not parse")
	}
	if cfg.ConnectTimeout == 0 {
		cfg.ConnectTimeout = 10 * time.Second
	}
	cfg.RuntimeParams["application_name"] = "artex-mcp"
	cfg.RuntimeParams["default_transaction_read_only"] = "on"
	if o.MaxConns <= 0 {
		o.MaxConns = 3
	}
	if o.MaxIdle <= 0 {
		o.MaxIdle = 5 * time.Minute
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	dial := func(ctx context.Context) (*pgx.Conn, error) { return pgx.ConnectConfig(ctx, cfg) }
	d := &DB{pool: newPool(dial, o.MaxConns, o.MaxIdle, time.Now), log: o.Logger, tasks: map[int64]int64{}}
	if err := d.check(ctx); err != nil {
		d.Close()
		return nil, err
	}
	return d, nil
}

func (d *DB) check(ctx context.Context) error {
	var views, privileged bool
	if err := d.withConn(ctx, "check", func(c *pgx.Conn) error {
		return c.QueryRow(ctx, qCheck).Scan(&views, &privileged)
	}); err != nil {
		return err
	}
	switch {
	case privileged:
		return errors.New("artexdb: the read-only DSN's role can read ARTEX's tables directly; use the artex_brain_ro role")
	case !views:
		return errors.New("artexdb: the brain_ro views are missing; run `artex-mcp setup apply`")
	}
	return nil
}

// Close closes the connections.
func (d *DB) Close() { d.pool.close() }

// Ping checks that the database answers on a pooled connection, for the
// status page's live check.
func (d *DB) Ping(ctx context.Context) error {
	return d.withConn(ctx, "ping", func(c *pgx.Conn) error { return c.Ping(ctx) })
}

// withConn runs fn on a pooled connection. A connection that broke during
// the call is discarded and the call is tried once more on a fresh one (for
// example after a database restart); every query here only reads, so a
// second try is safe.
func (d *DB) withConn(ctx context.Context, what string, fn func(*pgx.Conn) error) error {
	for attempt := 0; ; attempt++ {
		c, err := d.pool.acquire(ctx)
		if err != nil {
			return fmt.Errorf("artexdb: %s: %w", what, err)
		}
		err = fn(c)
		var pgErr *pgconn.PgError
		dead := c.IsClosed()
		reuse := !dead && (err == nil || errors.As(err, &pgErr) || errors.Is(err, pgx.ErrNoRows))
		d.pool.release(c, reuse)
		if err == nil {
			return nil
		}
		if dead && attempt == 0 && ctx.Err() == nil {
			d.log.Warn("artexdb: database connection lost; retrying", "op", what)
			continue
		}
		return fmt.Errorf("artexdb: %s: %w", what, err)
	}
}

// TaskForExploration maps an exploration id to its live task's id. A found
// mapping is cached: it never changes (tasks.exploration_id is fixed at
// creation). Unknown ids are looked up again on every call.
func (d *DB) TaskForExploration(ctx context.Context, explorationID int64) (int64, bool, error) {
	if explorationID <= 0 {
		return 0, false, nil
	}
	d.mu.RLock()
	id, ok := d.tasks[explorationID]
	d.mu.RUnlock()
	if ok {
		return id, true, nil
	}
	err := d.withConn(ctx, "resolve task", func(c *pgx.Conn) error {
		return c.QueryRow(ctx, qResolve, explorationID).Scan(&id)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	d.mu.Lock()
	if len(d.tasks) >= maxCached {
		d.tasks = map[int64]int64{}
	}
	d.tasks[explorationID] = id
	d.mu.Unlock()
	return id, true, nil
}
