package postgres_test

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/Tuskira/tusk-ai-secured-gateway/internal/store/postgres"
	"github.com/Tuskira/tusk-ai-secured-gateway/pkg/store"
)

// TestSAMLSSOMigration_DownUpAndCascade: 000018 accepts saml sessions and
// creates sso_assertion_uses, whose rows go with their tenant; the down
// migration removes saml sessions and the table, restores the old CHECK,
// and the up migration applies again cleanly.
func TestSAMLSSOMigration_DownUpAndCascade(t *testing.T) {
	rawURL := os.Getenv("GATEWAY_TEST_DATABASE_URL")
	if rawURL == "" {
		t.Skip("GATEWAY_TEST_DATABASE_URL not set; skipping Postgres migration test")
	}
	ctx := context.Background()

	schema := "gwtest_saml_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	admin, err := sql.Open("pgx", rawURL)
	if err != nil {
		t.Fatalf("open admin connection: %v", err)
	}
	if _, err := admin.ExecContext(ctx, fmt.Sprintf(`CREATE SCHEMA %q`, schema)); err != nil {
		admin.Close()
		t.Fatalf("create schema %q: %v", schema, err)
	}
	t.Cleanup(func() {
		_, _ = admin.ExecContext(context.Background(), fmt.Sprintf(`DROP SCHEMA %q CASCADE`, schema))
		admin.Close()
	})
	scopedURL, err := withSearchPath(rawURL, schema)
	if err != nil {
		t.Fatalf("build scoped DSN: %v", err)
	}
	db, err := sql.Open("pgx", scopedURL)
	if err != nil {
		t.Fatalf("open scoped connection: %v", err)
	}
	t.Cleanup(func() { db.Close() })

	st := postgres.New(db)
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	tn := &store.Tenant{Slug: "samlmig", Name: "SAML"}
	if err := st.Tenants().Create(ctx, tn); err != nil {
		t.Fatal(err)
	}
	u := &store.User{TenantID: tn.ID, Username: "alice@example.com", PasswordHash: "x", Role: store.UserRoleViewer}
	if err := st.Users().Create(ctx, u); err != nil {
		t.Fatal(err)
	}
	mkSession := func(method string) error {
		return st.UserSessions().Create(ctx, &store.UserSession{ID: uuid.NewString(), UserID: u.ID, TenantID: tn.ID,
			CSRFToken: "c", ExpiresAt: time.Now().Add(time.Hour), AuthMethod: method})
	}
	if err := mkSession(store.SessionAuthSAML); err != nil {
		t.Fatalf("create saml session after 000018: %v", err)
	}
	if err := mkSession("kerberos"); err == nil {
		t.Error("an unknown auth_method was accepted")
	}
	now := time.Now()
	if fresh, err := st.ConsumeSSOAssertion(ctx, tn.ID, "okta", "k1", now.Add(time.Minute), now); err != nil || !fresh {
		t.Fatalf("ConsumeSSOAssertion = %v, %v", fresh, err)
	}

	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join("migrations", name))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	if _, err := db.ExecContext(ctx, read("000018_saml_sso.down.sql")); err != nil {
		t.Fatalf("down: %v", err)
	}
	var n int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM user_sessions WHERE auth_method = 'saml'`).Scan(&n); err != nil || n != 0 {
		t.Errorf("saml sessions after down = %d, %v; want 0", n, err)
	}
	if err := mkSession(store.SessionAuthSAML); err == nil {
		t.Error("a saml session was accepted after the down migration")
	}
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM information_schema.tables WHERE table_schema = $1 AND table_name = 'sso_assertion_uses'`, schema).Scan(&n); err != nil || n != 0 {
		t.Errorf("sso_assertion_uses after down: count %d, %v", n, err)
	}
	if _, err := db.ExecContext(ctx, read("000018_saml_sso.up.sql")); err != nil {
		t.Fatalf("up again: %v", err)
	}
	if err := mkSession(store.SessionAuthSAML); err != nil {
		t.Fatalf("saml session after up again: %v", err)
	}

	// Rows go with their tenant.
	if _, err := st.ConsumeSSOAssertion(ctx, tn.ID, "okta", "k2", now.Add(time.Minute), now); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM user_sessions WHERE tenant_id = $1`, tn.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM users WHERE tenant_id = $1`, tn.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM tenants WHERE id = $1`, tn.ID); err != nil {
		t.Fatalf("delete tenant: %v", err)
	}
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM sso_assertion_uses`).Scan(&n); err != nil || n != 0 {
		t.Errorf("sso_assertion_uses rows after the tenant was deleted = %d, %v; want 0", n, err)
	}
}
