package setup

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"golang.org/x/crypto/bcrypt"

	sqlfiles "artex-mcp/deploy/sql"
	"artex-mcp/internal/artexapi"
	"artex-mcp/internal/artexdb"
	"artex-mcp/internal/config"
)

// database is what setup does with the Postgres administrator DSN.
type database interface {
	// UserExists reports whether any user has the name (case-insensitively).
	UserExists(ctx context.Context, username string) (bool, error)
	// LocalUser looks up the local, non-break-glass user with the name: its
	// id (0 when there is none) and whether password is its password.
	LocalUser(ctx context.Context, username string, password config.Secret) (id int64, ours bool, err error)
	// CreateUser inserts the user and returns its id (artexdb.ErrUserExists).
	CreateUser(ctx context.Context, username string, password config.Secret) (int64, error)
	// DeleteUser deletes the local, non-break-glass user with both the id and
	// the name, in one statement. It reports whether a user was deleted.
	DeleteUser(ctx context.Context, id int64, username string) (bool, error)
	// RoleOID returns the OID of the role artex_brain_ro, 0 when there is none.
	RoleOID(ctx context.Context) (uint32, error)
	// RoleLogin logs in with the read-only DSN and returns the OID of the role
	// it logged in as; ok is false when the server refuses the login (another
	// password, or no such role).
	RoleLogin(ctx context.Context, dsn config.Secret) (oid uint32, ok bool, err error)
	// ApplyRole applies brain_ro.sql and the password to the role with the OID,
	// or creates the role when oid is 0, and returns the role's OID
	// (artexdb.ErrRoleChanged, and nothing changes, when the role is not that
	// one).
	ApplyRole(ctx context.Context, oid uint32, password config.Secret) (uint32, error)
	// DropRole drops the role and the brain_ro views while the role has the
	// OID; the check and the drop are one transaction. It reports whether it
	// dropped the role.
	DropRole(ctx context.Context, oid uint32) (bool, error)
}

// profileAPI manages ARTEX's LLM profiles (*artexapi.Setup).
type profileAPI interface {
	Profiles(ctx context.Context) ([]artexapi.Profile, error)
	CreateProfile(ctx context.Context, p artexapi.ProfileSpec) (int64, error)
	DeleteProfile(ctx context.Context, id int64) error
	Close(ctx context.Context)
}

// deps are setup's connections to the outside, replaced in tests.
type deps struct {
	db       func(adminDSN config.Secret) database
	profiles func(o artexapi.Options) (profileAPI, error)
	// serviceModels logs in with the runtime client, as serve does, and
	// returns ProfileModels.
	serviceModels func(ctx context.Context, o artexapi.Options) (map[int64]string, error)
	// checkReadOnly connects with the read-only DSN and checks the role's
	// limits.
	checkReadOnly func(ctx context.Context, dsn config.Secret) error
	rand          io.Reader
	now           func() time.Time
}

func realDeps() deps {
	return deps{
		db: func(dsn config.Secret) database { return pgAdmin{dsn: dsn} },
		profiles: func(o artexapi.Options) (profileAPI, error) {
			return artexapi.NewSetup(o)
		},
		serviceModels: func(ctx context.Context, o artexapi.Options) (map[int64]string, error) {
			cl, err := artexapi.New(o)
			if err != nil {
				return nil, err
			}
			defer cl.Close(context.WithoutCancel(ctx))
			return cl.ProfileModels(ctx)
		},
		checkReadOnly: checkReadOnly,
		rand:          rand.Reader,
		now:           time.Now,
	}
}

// pgAdmin is the database side with the administrator DSN. Creating and
// dropping go through artexdb's setup helpers; the lookups are its own.
type pgAdmin struct{ dsn config.Secret }

func connect(ctx context.Context, dsn config.Secret, what string) (*pgx.Conn, error) {
	cfg, err := pgx.ParseConfig(dsn.Value())
	if err != nil {
		return nil, fmt.Errorf("setup: the %s DSN does not parse", what)
	}
	if cfg.ConnectTimeout == 0 {
		cfg.ConnectTimeout = 10 * time.Second
	}
	cfg.RuntimeParams["application_name"] = "artex-mcp setup"
	c, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("setup: connect with the %s DSN: %w", what, err)
	}
	return c, nil
}

func (p pgAdmin) query(ctx context.Context, fn func(*pgx.Conn) error) error {
	c, err := connect(ctx, p.dsn, "admin")
	if err != nil {
		return err
	}
	defer c.Close(context.WithoutCancel(ctx))
	return fn(c)
}

func (p pgAdmin) UserExists(ctx context.Context, username string) (bool, error) {
	var ok bool
	err := p.query(ctx, func(c *pgx.Conn) error {
		return c.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM users WHERE lower(username) = lower($1))`, username).Scan(&ok)
	})
	return ok, err
}

func (p pgAdmin) LocalUser(ctx context.Context, username string, password config.Secret) (int64, bool, error) {
	var id int64
	var hash *string
	err := p.query(ctx, func(c *pgx.Conn) error {
		return c.QueryRow(ctx, `SELECT id, password_hash FROM users
WHERE lower(username) = lower($1) AND source = 'local' AND NOT is_break_glass`, username).Scan(&id, &hash)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	ours := hash != nil && password.IsSet() && bcrypt.CompareHashAndPassword([]byte(*hash), []byte(password.Value())) == nil
	return id, ours, nil
}

func (p pgAdmin) CreateUser(ctx context.Context, username string, password config.Secret) (int64, error) {
	return artexdb.CreateServiceUser(ctx, p.dsn, username, password)
}

func (p pgAdmin) DeleteUser(ctx context.Context, id int64, username string) (bool, error) {
	return artexdb.DeleteServiceUser(ctx, p.dsn, id, username)
}

func (p pgAdmin) RoleOID(ctx context.Context) (uint32, error) {
	var oid uint32
	err := p.query(ctx, func(c *pgx.Conn) error {
		return c.QueryRow(ctx, `SELECT oid FROM pg_catalog.pg_roles WHERE rolname = $1`, sqlfiles.ReadOnlyRole).Scan(&oid)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	return oid, err
}

// RoleLogin connects with dsn, the read-only DSN, not the admin DSN. A login
// proves the password only where the server asks for one, as ARTEX's stack
// does on every TCP connection (SCRAM).
func (p pgAdmin) RoleLogin(ctx context.Context, dsn config.Secret) (uint32, bool, error) {
	c, err := connect(ctx, dsn, "read-only")
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && strings.HasPrefix(pgErr.Code, "28") { // invalid authorization: a wrong password, no such role
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	defer c.Close(context.WithoutCancel(ctx))
	var oid uint32
	if err := c.QueryRow(ctx, `SELECT oid FROM pg_catalog.pg_roles WHERE rolname = current_user`).Scan(&oid); err != nil {
		return 0, false, fmt.Errorf("setup: look up the read-only DSN's role: %w", err)
	}
	return oid, true, nil
}

func (p pgAdmin) ApplyRole(ctx context.Context, oid uint32, password config.Secret) (uint32, error) {
	return artexdb.ApplyReadOnlyRole(ctx, p.dsn, oid, password)
}

func (p pgAdmin) DropRole(ctx context.Context, oid uint32) (bool, error) {
	return artexdb.DropReadOnlyRole(ctx, p.dsn, oid)
}

// writeProbes must each fail with insufficient_privilege (42501) for the
// read-only role, even inside a READ WRITE transaction: the role's
// default_transaction_read_only is a session default it could switch off,
// so the limit that counts is the missing privilege.
var writeProbes = []string{
	`DELETE FROM public.tasks WHERE false`,
	`CREATE TABLE brain_ro.artex_mcp_probe (x int)`,
}

// checkReadOnly opens the read-only DSN the way serve does (artexdb.Open
// refuses a role that can read ARTEX's tables directly), then checks that
// writes are refused.
func checkReadOnly(ctx context.Context, dsn config.Secret) error {
	db, err := artexdb.Open(ctx, dsn, artexdb.Options{MaxConns: 1})
	if err != nil {
		return err
	}
	db.Close()
	c, err := connect(ctx, dsn, "read-only")
	if err != nil {
		return err
	}
	defer c.Close(context.WithoutCancel(ctx))
	for _, q := range writeProbes {
		tx, err := c.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadWrite})
		if err != nil {
			return fmt.Errorf("setup: begin: %w", err)
		}
		_, err = tx.Exec(ctx, q)
		_ = tx.Rollback(ctx)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "42501" {
			return fmt.Errorf("setup: the read-only role was not refused a write (%q: %v)", q, err)
		}
	}
	return nil
}
