package postgres

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/Tuskira/tusk-ai-secured-gateway/pkg/store"
)

var _ store.SSOAssertionStore = (*Store)(nil)

// ConsumeSSOAssertion implements store.SSOAssertionStore. The primary key
// and ON CONFLICT make the claim atomic, so replicas racing on one
// assertion get exactly one true. An expired row is reclaimed in place;
// expired rows of the same tenant and provider are purged on each write
// (logins are rare and the index makes it cheap), so no background
// routine is needed.
func (s *Store) ConsumeSSOAssertion(ctx context.Context, tenantID, provider, assertionKey string, expiresAt, now time.Time) (bool, error) {
	if _, err := s.db.ExecContext(ctx,
		`DELETE FROM sso_assertion_uses WHERE tenant_id = $1 AND provider = $2 AND expires_at <= $3`,
		tenantID, provider, now); err != nil {
		return false, err
	}
	var one int
	err := s.db.QueryRowContext(ctx, `
		INSERT INTO sso_assertion_uses (tenant_id, provider, assertion_key, expires_at)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (tenant_id, provider, assertion_key) DO UPDATE
		   SET expires_at = EXCLUDED.expires_at, used_at = now()
		 WHERE sso_assertion_uses.expires_at <= $5
		RETURNING 1`, tenantID, provider, assertionKey, expiresAt, now).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		// A conflict with an unexpired row: already used.
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}
