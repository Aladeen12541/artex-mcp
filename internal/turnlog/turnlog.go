// Package turnlog is artex-mcp's own SQLite store (implementation plan §6.8):
// turn and action audit metadata with UTC retention, route overrides and
// automatic grants. It implements core.Recorder, core.RouteStore and
// auth.GrantStore.
//
// Only metadata is stored: opaque ids, enumerated codes, timestamps, token
// counts and, for a refused tool call, the JSON pointer of the argument at
// fault (argument names and array indices only). Message bodies, tool
// arguments, hashes and error text are never written; values that are not
// well-formed ids, codes or pointers are rejected.
// The directory must be owner-only; the database and its WAL/SHM journals
// are created mode 0600.
package turnlog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	_ "modernc.org/sqlite" // database/sql driver "sqlite"
)

// Options tunes a Store. The zero value is usable.
type Options struct {
	Retention       time.Duration    // default 30 days
	CleanupInterval time.Duration    // default 24h
	Heartbeat       time.Duration    // how often Run records liveness; default 1m
	Now             func() time.Time // default time.Now
	Logger          *slog.Logger     // default slog.Default()
}

// Store is the turnlog database.
type Store struct {
	db        *sql.DB
	retention time.Duration
	cleanupEv time.Duration
	heartbeat time.Duration
	now       func() time.Time
	log       *slog.Logger

	runID int64    // 0 for an admin handle
	lock  *os.File // single-server lock; nil for an admin handle

	mu        sync.Mutex
	lastClean time.Time
	cleanErr  error

	closeOnce  sync.Once
	closeError error
}

const schema = `
CREATE TABLE IF NOT EXISTS turns (
	id                INTEGER PRIMARY KEY,
	task_id           INTEGER NOT NULL,
	session_id        TEXT    NOT NULL,
	seq               INTEGER NOT NULL,
	principal_id      TEXT    NOT NULL,
	route_kind        TEXT    NOT NULL,
	started_at        INTEGER NOT NULL,
	ended_at          INTEGER NOT NULL,
	outcome_code      TEXT    NOT NULL,
	prompt_tokens     INTEGER NOT NULL,
	completion_tokens INTEGER NOT NULL,
	usage_estimated   INTEGER NOT NULL
) STRICT;
CREATE INDEX IF NOT EXISTS turns_task_ended ON turns(task_id, ended_at);
CREATE INDEX IF NOT EXISTS turns_ended ON turns(ended_at);

CREATE TABLE IF NOT EXISTS actions (
	id             INTEGER PRIMARY KEY,
	ts             INTEGER NOT NULL,
	principal_id   TEXT    NOT NULL,
	operation_code TEXT    NOT NULL,
	task_id        INTEGER NOT NULL,
	decision_code  TEXT    NOT NULL,
	outcome_code   TEXT    NOT NULL,
	arg_path       TEXT    NOT NULL DEFAULT ''
) STRICT;
CREATE INDEX IF NOT EXISTS actions_task_ts ON actions(task_id, ts);
CREATE INDEX IF NOT EXISTS actions_ts ON actions(ts);

CREATE TABLE IF NOT EXISTS routes (
	task_id   INTEGER NOT NULL,
	role      TEXT    NOT NULL,
	route     TEXT    NOT NULL,
	on_absent TEXT    NOT NULL,
	set_by    TEXT    NOT NULL,
	set_at    INTEGER NOT NULL,
	PRIMARY KEY (task_id, role)
) STRICT;

CREATE TABLE IF NOT EXISTS grants (
	principal_id TEXT    NOT NULL,
	task_id      INTEGER NOT NULL,
	grant_code   TEXT    NOT NULL,
	source       TEXT    NOT NULL,
	granted_at   INTEGER NOT NULL,
	PRIMARY KEY (principal_id, task_id, grant_code)
) STRICT;

-- One row per server run; ended_at stays NULL until a clean shutdown, so a
-- NULL found at startup marks a run that ended without recording its tail.
CREATE TABLE IF NOT EXISTS runs (
	id          INTEGER PRIMARY KEY,
	started_at  INTEGER NOT NULL,
	last_seen   INTEGER NOT NULL,
	ended_at    INTEGER,
	interrupted INTEGER NOT NULL DEFAULT 0
) STRICT;

-- Per task and table: the newest record removed by retention, so status can
-- say that a task's history is partial and from when it is complete.
CREATE TABLE IF NOT EXISTS pruned (
	task_id INTEGER NOT NULL,
	kind    TEXT    NOT NULL,
	through INTEGER NOT NULL,
	PRIMARY KEY (task_id, kind)
) STRICT;
`

// Open opens the store for the server. It takes an exclusive lock (one
// server per database), marks a previous run that did not shut down cleanly
// as interrupted, starts a new run and removes expired records. Call Run to
// keep cleaning up daily and Close on shutdown.
func Open(ctx context.Context, path string, opts Options) (*Store, error) {
	s, err := open(ctx, path, opts)
	if err != nil {
		return nil, err
	}
	if err := s.startRun(ctx, path); err != nil {
		s.db.Close()
		if s.lock != nil {
			s.lock.Close()
		}
		return nil, err
	}
	if _, err := s.Cleanup(ctx); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

// OpenAdmin opens the store for CLI commands next to a running server (for
// example to remove automatic grants): no lock, no run tracking, no cleanup.
func OpenAdmin(ctx context.Context, path string) (*Store, error) {
	return open(ctx, path, Options{})
}

func open(ctx context.Context, path string, opts Options) (*Store, error) {
	if path == "" || strings.ContainsAny(path, "?#") {
		return nil, fmt.Errorf("turnlog: invalid path %q", path)
	}
	if err := prepareFiles(path); err != nil {
		return nil, fmt.Errorf("turnlog: %w", err)
	}
	// A plain file name (no "file:" URI), so no character in the path is
	// interpreted; the driver strips the query and applies the pragmas.
	dsn := path + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_txlock=immediate"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("turnlog: %w", err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.ExecContext(ctx, schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("turnlog: create schema: %w", err)
	}
	if err := addArgPath(ctx, db); err != nil {
		db.Close()
		return nil, fmt.Errorf("turnlog: add actions.arg_path: %w", err)
	}
	// SQLite gives the journals the database file's mode; tighten any left
	// over from an older run anyway.
	for _, suffix := range []string{"-wal", "-shm"} {
		if err := tighten(path + suffix); err != nil && !errors.Is(err, fs.ErrNotExist) {
			db.Close()
			return nil, fmt.Errorf("turnlog: %w", err)
		}
	}
	s := &Store{
		db:        db,
		retention: opts.Retention,
		cleanupEv: opts.CleanupInterval,
		heartbeat: opts.Heartbeat,
		now:       opts.Now,
		log:       opts.Logger,
	}
	if s.retention <= 0 {
		s.retention = 30 * 24 * time.Hour
	}
	if s.cleanupEv <= 0 {
		s.cleanupEv = 24 * time.Hour
	}
	if s.heartbeat <= 0 {
		s.heartbeat = time.Minute
	}
	if s.now == nil {
		s.now = time.Now
	}
	if s.log == nil {
		s.log = slog.Default()
	}
	return s, nil
}

// addArgPath adds actions.arg_path to a database created before it existed.
func addArgPath(ctx context.Context, db *sql.DB) error {
	var n int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pragma_table_info('actions') WHERE name = 'arg_path'`).Scan(&n); err != nil || n > 0 {
		return err
	}
	_, err := db.ExecContext(ctx, `ALTER TABLE actions ADD COLUMN arg_path TEXT NOT NULL DEFAULT ''`)
	return err
}

// prepareFiles makes sure the directory is owner-only and the database file
// exists with mode 0600 before SQLite opens it.
func prepareFiles(path string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	fi, err := os.Stat(dir)
	if err != nil {
		return err
	}
	if perm := fi.Mode().Perm(); perm&0o077 != 0 {
		return fmt.Errorf("directory %s has mode %04o; use a dedicated directory that only the artex-mcp user can access (mode 0700)", dir, perm)
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	f.Close()
	return tighten(path)
}

// tighten sets a regular file to mode 0600; anything else is an error.
func tighten(path string) error {
	fi, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", path)
	}
	if fi.Mode().Perm() != 0o600 {
		return os.Chmod(path, 0o600)
	}
	return nil
}

func (s *Store) startRun(ctx context.Context, path string) error {
	lock, err := os.OpenFile(path+".lock", os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return fmt.Errorf("turnlog: %w", err)
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lock.Close()
		return fmt.Errorf("turnlog: %s is in use by another artex-mcp server", path)
	}
	s.lock = lock
	now := ms(s.now())
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("turnlog: %w", err)
	}
	defer tx.Rollback()
	// We hold the lock, so any run still open was cut short.
	res, err := tx.ExecContext(ctx, `UPDATE runs SET interrupted = 1, ended_at = last_seen WHERE ended_at IS NULL`)
	if err != nil {
		return fmt.Errorf("turnlog: recover runs: %w", err)
	}
	if n, _ := res.RowsAffected(); n > 0 {
		s.log.Warn("turnlog: previous run ended without a clean shutdown; turns in flight then were not recorded", "runs", n)
	}
	if err := tx.QueryRowContext(ctx, `INSERT INTO runs (started_at, last_seen) VALUES (?, ?) RETURNING id`, now, now).Scan(&s.runID); err != nil {
		return fmt.Errorf("turnlog: start run: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("turnlog: %w", err)
	}
	return nil
}

// Run removes expired records every CleanupInterval and records liveness
// every Heartbeat, until ctx is done.
func (s *Store) Run(ctx context.Context) {
	clean := time.NewTicker(s.cleanupEv)
	defer clean.Stop()
	beat := time.NewTicker(s.heartbeat)
	defer beat.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-beat.C:
			if s.runID != 0 {
				if _, err := s.db.ExecContext(ctx, `UPDATE runs SET last_seen = ? WHERE id = ?`, ms(s.now()), s.runID); err != nil && ctx.Err() == nil {
					s.log.Warn("turnlog: heartbeat failed", "err", err)
				}
			}
		case <-clean.C:
			_, _ = s.Cleanup(ctx)
		}
	}
}

// CleanupResult counts what a cleanup removed.
type CleanupResult struct {
	Cutoff  time.Time
	Turns   int64
	Actions int64
}

// Cleanup removes, in one transaction, turns that ended and actions that
// happened before now minus the retention (UTC), old run rows and old
// partial-history markers. Route overrides and grants are not audit records
// and are not affected. A failure is logged at error level and reported by
// Summary until a later cleanup succeeds.
func (s *Store) Cleanup(ctx context.Context) (CleanupResult, error) {
	cutoff := s.now().UTC().Add(-s.retention)
	res := CleanupResult{Cutoff: cutoff}
	err := s.cleanup(ctx, ms(cutoff), &res)
	s.mu.Lock()
	s.cleanErr = err
	if err == nil {
		s.lastClean = s.now().UTC()
	}
	s.mu.Unlock()
	if err != nil {
		s.log.Error("turnlog: retention cleanup failed; expired records are kept until it succeeds", "err", err)
		return res, fmt.Errorf("turnlog: cleanup: %w", err)
	}
	if res.Turns > 0 || res.Actions > 0 {
		s.log.Info("turnlog: retention cleanup", "turns", res.Turns, "actions", res.Actions)
	}
	return res, nil
}

func (s *Store) cleanup(ctx context.Context, cutoff int64, res *CleanupResult) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	steps := []struct {
		q    string
		args []any
		n    *int64
	}{
		{`INSERT INTO pruned (task_id, kind, through)
		  SELECT task_id, 'turns', MAX(ended_at) FROM turns WHERE ended_at < ? GROUP BY task_id
		  ON CONFLICT (task_id, kind) DO UPDATE SET through = MAX(through, excluded.through)`, []any{cutoff}, nil},
		{`INSERT INTO pruned (task_id, kind, through)
		  SELECT task_id, 'actions', MAX(ts) FROM actions WHERE ts < ? GROUP BY task_id
		  ON CONFLICT (task_id, kind) DO UPDATE SET through = MAX(through, excluded.through)`, []any{cutoff}, nil},
		{`DELETE FROM turns WHERE ended_at < ?`, []any{cutoff}, &res.Turns},
		{`DELETE FROM actions WHERE ts < ?`, []any{cutoff}, &res.Actions},
		{`DELETE FROM runs WHERE ended_at IS NOT NULL AND ended_at < ?`, []any{cutoff}, nil},
		// A marker outlives the records it describes by one retention period.
		{`DELETE FROM pruned WHERE through < ?`, []any{cutoff - s.retention.Milliseconds()}, nil},
	}
	for _, st := range steps {
		r, err := tx.ExecContext(ctx, st.q, st.args...)
		if err != nil {
			return err
		}
		if st.n != nil {
			*st.n, _ = r.RowsAffected()
		}
	}
	return tx.Commit()
}

// Close ends the run cleanly, releases the lock and closes the database.
func (s *Store) Close() error {
	s.closeOnce.Do(func() {
		var errs []error
		if s.runID != 0 {
			now := ms(s.now())
			if _, err := s.db.Exec(`UPDATE runs SET ended_at = ?, last_seen = ? WHERE id = ?`, now, now, s.runID); err != nil {
				errs = append(errs, err)
			}
		}
		errs = append(errs, s.db.Close())
		if s.lock != nil {
			errs = append(errs, s.lock.Close())
		}
		if err := errors.Join(errs...); err != nil {
			s.closeError = fmt.Errorf("turnlog: close: %w", err)
		}
	})
	return s.closeError
}

func ms(t time.Time) int64 { return t.UnixMilli() }

func fromMS(v int64) time.Time { return time.UnixMilli(v).UTC() }
