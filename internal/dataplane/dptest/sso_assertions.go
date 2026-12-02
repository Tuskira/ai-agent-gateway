package dptest

import (
	"context"
	"sync"
	"time"

	"github.com/Tuskira/tusk-ai-secured-gateway/pkg/store"
)

var _ store.SSOAssertionStore = (*Store)(nil)

// ssoAssertionUses backs ConsumeSSOAssertion: (tenant, provider, key) ->
// expires_at. It has its own lock so the zero Store needs no setup.
type ssoAssertionUses struct {
	mu   sync.Mutex
	rows map[[3]string]time.Time
}

// ConsumeSSOAssertion implements store.SSOAssertionStore in memory, with
// the semantics pkg/store/storetest asserts.
func (s *Store) ConsumeSSOAssertion(_ context.Context, tenantID, provider, assertionKey string, expiresAt, now time.Time) (bool, error) {
	u := &s.ssoUses
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.rows == nil {
		u.rows = map[[3]string]time.Time{}
	}
	k := [3]string{tenantID, provider, assertionKey}
	if exp, ok := u.rows[k]; ok && exp.After(now) {
		return false, nil
	}
	u.rows[k] = expiresAt
	return true, nil
}
