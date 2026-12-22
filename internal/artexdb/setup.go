package artexdb

import (
	"context"
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"golang.org/x/crypto/bcrypt"

	sqlfiles "artex-mcp/deploy/sql"
	"artex-mcp/internal/config"
)

// Setup helpers (plan §6.13). They take an administrator DSN for ARTEX's
// database (the database owner) and are used by `artex-mcp setup` only.

// ErrUserExists is returned when an ARTEX user with the name exists
// (usernames are unique regardless of letter case).
var ErrUserExists = errors.New("artexdb: an ARTEX user with this name already exists")

// breakGlassUser is ARTEX's seeded emergency account; it is never touched.
const breakGlassUser = "ARTEX"

// adminConnect opens one administrator connection.
func adminConnect(ctx context.Context, dsn config.Secret) (*pgx.Conn, error) {
	cfg, err := pgx.ParseConfig(dsn.Value())
	if err != nil {
		return nil, errors.New("artexdb: the administrator DSN does not parse")
	}
	if cfg.ConnectTimeout == 0 {
		cfg.ConnectTimeout = 10 * time.Second
	}
	cfg.RuntimeParams["application_name"] = "artex-mcp setup"
	c, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("artexdb: connect: %w", err)
	}
	return c, nil
}

// checkUsername mirrors ARTEX's validUsername (db/users.go) on a trimmed name.
func checkUsername(name string) error {
	switch {
	case name == "":
		return errors.New("artexdb: username is required")
	case !utf8.ValidString(name) || utf8.RuneCountInString(name) > 128:
		return errors.New("artexdb: username must be valid UTF-8 of at most 128 characters")
	case strings.IndexFunc(name, unicode.IsControl) >= 0:
		return errors.New("artexdb: username contains a control character")
	case strings.EqualFold(name, breakGlassUser):
		return errors.New("artexdb: the break-glass account is not a service account")
	}
	return nil
}

// CreateServiceUser inserts a local ARTEX user for artex-mcp, exactly as
// ARTEX's db.CreateUser does (bcrypt at DefaultCost, source local), and
// returns its id. The password must be 16 to 72 bytes.
func CreateServiceUser(ctx context.Context, adminDSN config.Secret, username string, password config.Secret) (int64, error) {
	username = strings.TrimSpace(username)
	if err := checkUsername(username); err != nil {
		return 0, err
	}
	if n := len(password.Value()); n < 16 || n > 72 {
		return 0, errors.New("artexdb: the service password must be 16 to 72 bytes")
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password.Value()), bcrypt.DefaultCost)
	if err != nil {
		return 0, fmt.Errorf("artexdb: hash password: %w", err)
	}
	c, err := adminConnect(ctx, adminDSN)
	if err != nil {
		return 0, err
	}
	defer c.Close(context.WithoutCancel(ctx))
	var id int64
	err = c.QueryRow(ctx, `INSERT INTO users (username, display_name, email, password_hash, source)
VALUES ($1, $2, $3, NULLIF($4, ''), $5) RETURNING id`, username, "artex-mcp service account", "", string(hash), "local").Scan(&id)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "uq_users_username_lower" {
		return 0, ErrUserExists
	}
	if err != nil {
		return 0, fmt.Errorf("artexdb: create service user: %w", err)
	}
	return id, nil
}

// DeleteServiceUser deletes the local, non-break-glass ARTEX user with both
// the id and the name (its sessions go with it), in one statement, so a user
// created again under the name since is never deleted. It reports whether a
// user was deleted.
func DeleteServiceUser(ctx context.Context, adminDSN config.Secret, id int64, username string) (bool, error) {
	username = strings.TrimSpace(username)
	if err := checkUsername(username); err != nil {
		return false, err
	}
	if id <= 0 {
		return false, errors.New("artexdb: a user id is required")
	}
	c, err := adminConnect(ctx, adminDSN)
	if err != nil {
		return false, err
	}
	defer c.Close(context.WithoutCancel(ctx))
	tag, err := c.Exec(ctx, `DELETE FROM users
WHERE id = $1 AND lower(username) = lower($2) AND source = 'local' AND NOT is_break_glass`, id, username)
	if err != nil {
		return false, fmt.Errorf("artexdb: delete service user: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// roPasswordRE: printable ASCII without spaces, so SASLprep leaves the
// password unchanged and the client-side SCRAM verifier matches.
var roPasswordRE = regexp.MustCompile(`^[\x21-\x7e]{16,128}$`)

// ErrRoleChanged is returned when the role artex_brain_ro is not the one the
// caller named: it exists although a new role was asked for, or it is gone or
// has another OID (it was dropped, or replaced under the same name).
var ErrRoleChanged = errors.New("artexdb: the role artex_brain_ro is not the one expected")

// qRoleOID is the read-only role's OID (pg_roles.oid); no row when there is
// none. A role dropped and created again under the name gets another OID.
const qRoleOID = `SELECT oid FROM pg_catalog.pg_roles WHERE rolname = $1`

// ApplyReadOnlyRole runs brain_ro.sql (role artex_brain_ro, schema and views,
// idempotent) and sets the role's password as a SCRAM-SHA-256 verifier
// computed here, so the plain password never reaches the server or its log.
// oid is the OID of the role to update, or 0 to create the role: the script
// runs only while the role is that one (ErrRoleChanged, and nothing changes,
// when it is not). The script commits on its own, so the password follows in
// a second transaction, again only for the role with that OID (for a new
// role, the OID read right after the script). It returns the role's OID.
func ApplyReadOnlyRole(ctx context.Context, adminDSN config.Secret, oid uint32, roPassword config.Secret) (uint32, error) {
	if !roPasswordRE.MatchString(roPassword.Value()) {
		return 0, errors.New("artexdb: the read-only password must be 16 to 128 printable ASCII characters without spaces")
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return 0, fmt.Errorf("artexdb: %w", err)
	}
	verifier, err := scramVerifier(roPassword.Value(), salt, 4096)
	if err != nil {
		return 0, err
	}
	c, err := adminConnect(ctx, adminDSN)
	if err != nil {
		return 0, err
	}
	defer c.Close(context.WithoutCancel(ctx))
	ok, err := runOnRole(ctx, c, oid, "brain_ro.sql", sqlfiles.BrainRO)
	if err != nil {
		return 0, err
	}
	if !ok {
		return 0, ErrRoleChanged
	}
	if oid == 0 {
		err := c.QueryRow(ctx, qRoleOID, sqlfiles.ReadOnlyRole).Scan(&oid)
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, ErrRoleChanged
		}
		if err != nil {
			return 0, fmt.Errorf("artexdb: look up the read-only role: %w", err)
		}
	}
	setPassword := "ALTER ROLE " + sqlfiles.ReadOnlyRole + " PASSWORD '" + verifier + "'; COMMIT"
	if ok, err = runOnRole(ctx, c, oid, "the read-only password", setPassword); err != nil {
		return 0, err
	}
	if !ok {
		return 0, ErrRoleChanged
	}
	return oid, nil
}

// DropReadOnlyRole runs brain_ro_drop.sql (the brain_ro schema and the role
// go) only while the role artex_brain_ro is the one with the OID, so a role
// created again under the name is never dropped. It reports whether it
// dropped the role; when there is no role with the name, or it has another
// OID, nothing changes.
func DropReadOnlyRole(ctx context.Context, adminDSN config.Secret, oid uint32) (bool, error) {
	if oid == 0 {
		return false, errors.New("artexdb: a role OID is required")
	}
	c, err := adminConnect(ctx, adminDSN)
	if err != nil {
		return false, err
	}
	defer c.Close(context.WithoutCancel(ctx))
	return runOnRole(ctx, c, oid, "brain_ro_drop.sql", sqlfiles.BrainRODrop)
}

// runOnRole runs script (brain_ro.sql, brain_ro_drop.sql or the password
// change, each ending with COMMIT) only while the role artex_brain_ro has the
// OID, or, for oid 0, while there is no such role. The check and the script
// are one transaction: it is begun here, and inside it a script's own BEGIN
// only draws a warning ("there is already a transaction in progress") while
// its COMMIT commits the check with the script. It reports whether the check
// held; when it did not, nothing changed. On an error the transaction is left
// open: closing the connection rolls it back.
func runOnRole(ctx context.Context, c *pgx.Conn, oid uint32, name, script string) (bool, error) {
	if _, err := c.Exec(ctx, "BEGIN"); err != nil {
		return false, fmt.Errorf("artexdb: begin: %w", err)
	}
	var cur uint32
	err := c.QueryRow(ctx, qRoleOID, sqlfiles.ReadOnlyRole).Scan(&cur)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, fmt.Errorf("artexdb: look up the read-only role: %w", err)
	}
	if cur != oid {
		if _, err := c.Exec(ctx, "ROLLBACK"); err != nil {
			return false, fmt.Errorf("artexdb: rollback: %w", err)
		}
		return false, nil
	}
	if _, err := c.Exec(ctx, script); err != nil {
		return false, fmt.Errorf("artexdb: apply %s: %w", name, err)
	}
	if c.PgConn().TxStatus() != 'I' {
		return false, fmt.Errorf("artexdb: %s did not commit", name)
	}
	return true, nil
}

var verifierRE = regexp.MustCompile(`^SCRAM-SHA-256\$[0-9]+:[A-Za-z0-9+/=]+\$[A-Za-z0-9+/=]+:[A-Za-z0-9+/=]+$`)

// scramVerifier computes a PostgreSQL SCRAM-SHA-256 password verifier
// (RFC 5802, RFC 7677): SCRAM-SHA-256$<iter>:<salt>$<StoredKey>:<ServerKey>.
func scramVerifier(password string, salt []byte, iter int) (string, error) {
	salted, err := pbkdf2.Key(sha256.New, password, salt, iter, sha256.Size)
	if err != nil {
		return "", fmt.Errorf("artexdb: %w", err)
	}
	clientKey := hmacSHA256(salted, "Client Key")
	storedKey := sha256.Sum256(clientKey)
	serverKey := hmacSHA256(salted, "Server Key")
	b64 := base64.StdEncoding.EncodeToString
	v := fmt.Sprintf("SCRAM-SHA-256$%d:%s$%s:%s", iter, b64(salt), b64(storedKey[:]), b64(serverKey))
	if !verifierRE.MatchString(v) {
		return "", errors.New("artexdb: malformed SCRAM verifier")
	}
	return v, nil
}

func hmacSHA256(key []byte, msg string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(msg))
	return m.Sum(nil)
}
