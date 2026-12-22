//go:build integration

// Integration test against PostgreSQL: the real database steps (service user,
// read-only role, the read-only checks of verify) with a fake ARTEX for the
// profiles. ARTEX_MCP_TEST_PG_DSN is an administrator DSN for a scratch
// database holding ARTEX's schema, as for internal/artexdb's integration
// tests. The test creates a uniquely named service user and the role
// artex_brain_ro and removes both; it skips when the role already exists.
// artexdb's integration tests use the same role: run packages one at a time.
//
//	ARTEX_MCP_TEST_PG_DSN='host=/path/to/socket user=artex dbname=artex' \
//	  go test -race -p 1 -tags integration ./internal/artexdb/ ./internal/setup/

package setup

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/url"
	"os"
	"testing"

	"artex-mcp/internal/config"
)

func TestIntegrationApplyVerifyRollback(t *testing.T) {
	dsn := os.Getenv("ARTEX_MCP_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("ARTEX_MCP_TEST_PG_DSN is not set")
	}
	ctx := context.Background()
	db := pgAdmin{dsn: config.NewSecret(dsn)}
	if _, err := db.UserExists(ctx, "x"); err != nil {
		t.Skipf("the database has no ARTEX schema: %v", err)
	}
	if oid, err := db.RoleOID(ctx); err != nil {
		t.Fatal(err)
	} else if oid != 0 {
		t.Skip("the role artex_brain_ro exists; this test does not touch a role it did not create")
	}

	h := newHarness(t)
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	h.cfg.Artex.Username = "artex-mcp-it-" + hex.EncodeToString(b)
	h.artex.db = db
	d := h.deps()
	d.db = func(config.Secret) database { return db }
	d.checkReadOnly = checkReadOnly
	o := h.opts("codex")
	o.AdminDSN = config.NewSecret(dsn)
	t.Cleanup(func() {
		if id, _, err := db.LocalUser(ctx, h.cfg.Artex.Username, config.Secret{}); err == nil && id != 0 {
			_, _ = db.DeleteUser(ctx, id, h.cfg.Artex.Username)
		}
		if oid, err := db.RoleOID(ctx); err == nil && oid != 0 {
			_, _ = db.DropRole(ctx, oid)
		}
	})

	for round := 1; round <= 2; round++ {
		h.out.Reset()
		if err := apply(ctx, o, d); err != nil {
			t.Fatalf("round %d apply: %v\n%s", round, err, h.out.String())
		}
		oid, err := db.RoleOID(ctx)
		if err != nil || oid == 0 || h.roleStep().OID != oid {
			t.Fatalf("round %d: the manifest records OID %d for the role, the database has %d (%v)", round, h.roleStep().OID, oid, err)
		}
		if round == 1 {
			// A login with another password proves nothing, and is no error.
			u, err := url.Parse(h.env()[h.cfg.Artex.RODSNEnv])
			if err != nil {
				t.Fatal(err)
			}
			u.User = url.UserPassword(u.User.Username(), "wrong-"+hex.EncodeToString(b)+"-password")
			if got, ok, err := db.RoleLogin(ctx, config.NewSecret(u.String())); err != nil || ok || got != 0 {
				t.Errorf("a login with another password = %d, %v, %v; want it refused", got, ok, err)
			}
		}
		if round == 2 {
			// A manifest without the OID gets it from a login with the
			// read-only DSN in the env file.
			manifestWithoutRoleOID(t, h)
		}
		h.out.Reset()
		if err := apply(ctx, o, d); err != nil {
			t.Fatalf("round %d second apply: %v\n%s", round, err, h.out.String())
		}
		if got := h.roleStep().OID; got != oid {
			t.Fatalf("round %d: after the second apply the manifest records OID %d, want %d\n%s", round, got, oid, h.out.String())
		}
		h.out.Reset()
		if err := verify(ctx, o, d); err != nil {
			t.Fatalf("round %d verify: %v\n%s", round, err, h.out.String())
		}
		h.noSecretsIn(h.out.String())
		h.out.Reset()
		if _, err := rollback(ctx, o, d); err != nil {
			t.Fatalf("round %d rollback: %v\n%s", round, err, h.out.String())
		}
		if ok, _ := db.UserExists(ctx, h.cfg.Artex.Username); ok {
			t.Fatalf("round %d: the service user survived the rollback", round)
		}
		if oid, _ := db.RoleOID(ctx); oid != 0 {
			t.Fatalf("round %d: the read-only role survived the rollback", round)
		}
	}
}
