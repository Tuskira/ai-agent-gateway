package storetest

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Tuskira/tusk-ai-secured-gateway/pkg/store"
)

// RunSSOAssertionUses runs only the one-time SAML assertion use checks
// (the optional store.SSOAssertionStore capability), for stores that are
// not run against the full suite (the in-memory store in
// internal/dataplane/dptest). Run calls it too. A store without the
// capability is skipped.
func RunSSOAssertionUses(t *testing.T, newStore func(t *testing.T) store.Store) {
	t.Helper()
	t.Run("SSOAssertionUses", func(t *testing.T) { testSSOAssertionUses(t, newStore(t)) })
}

func testSSOAssertionUses(t *testing.T, s store.Store) {
	us, ok := s.(store.SSOAssertionStore)
	if !ok {
		t.Skip("store does not implement store.SSOAssertionStore")
	}
	ctx := context.Background()
	tenantA := mustCreateTenant(t, ctx, s, "sso-a")
	tenantB := mustCreateTenant(t, ctx, s, "sso-b")
	now := time.Now().UTC().Truncate(time.Microsecond)
	exp := now.Add(5 * time.Minute)
	key := unique("assertion")

	consume := func(tenantID, provider, k string, expiresAt, at time.Time) bool {
		t.Helper()
		fresh, err := us.ConsumeSSOAssertion(ctx, tenantID, provider, k, expiresAt, at)
		if err != nil {
			t.Fatalf("ConsumeSSOAssertion(%s, %s, %s): %v", tenantID, provider, k, err)
		}
		return fresh
	}

	if !consume(tenantA.ID, "okta", key, exp, now) {
		t.Fatal("first consume = false, want true")
	}
	if consume(tenantA.ID, "okta", key, exp, now) {
		t.Error("second consume of the same key = true, want false (replay)")
	}
	if consume(tenantA.ID, "okta", key, exp, now.Add(4*time.Minute)) {
		t.Error("consume before expiry = true, want false")
	}
	// Every key part is independent, and the tenant scopes the record.
	if !consume(tenantB.ID, "okta", key, exp, now) {
		t.Error("same key in another tenant = false, want true")
	}
	if !consume(tenantA.ID, "entra", key, exp, now) {
		t.Error("same key at another provider = false, want true")
	}
	if !consume(tenantA.ID, "okta", unique("assertion"), exp, now) {
		t.Error("another key = false, want true")
	}
	// Once expired (now >= expiresAt), the key may be recorded again.
	if !consume(tenantA.ID, "okta", key, exp.Add(10*time.Minute), exp) {
		t.Error("consume at expiry = false, want true (an expired record is reusable)")
	}
	if consume(tenantA.ID, "okta", key, exp.Add(10*time.Minute), exp.Add(time.Minute)) {
		t.Error("consume after the record was renewed = true, want false")
	}

	// Concurrency: exactly one of many simultaneous consumers wins.
	raced := unique("raced")
	var wins atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	errs := make(chan error, 16)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			fresh, err := us.ConsumeSSOAssertion(ctx, tenantA.ID, "okta", raced, exp, now)
			if err != nil {
				errs <- err
				return
			}
			if fresh {
				wins.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("concurrent consume: %v", err)
	}
	if n := wins.Load(); n != 1 {
		t.Errorf("16 concurrent consumers: %d won, want exactly 1", n)
	}
}
