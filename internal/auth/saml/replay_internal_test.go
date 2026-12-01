package saml

import (
	"context"
	"errors"
	"testing"
	"time"

	crewsaml "github.com/crewjam/saml"

	"github.com/Tuskira/tusk-ai-secured-gateway/internal/dataplane/dptest"
)

// The replay record must outlive the assertion: replicas read the clock at
// different moments and may disagree by some seconds, so a record that
// expired exactly when the library stops accepting the assertion could be
// purged by one replica while another still accepts it.
func TestReplayRecordOutlivesTheAssertion(t *testing.T) {
	st := dptest.New()
	acceptableUntil := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	now := acceptableUntil.Add(-time.Second)
	c := &replayCache{ctx: context.Background(), st: st, tenantID: "t", provider: "okta", issuer: "https://idp",
		now: func() time.Time { return now }}
	if err := c.Consume("id-1", acceptableUntil); err != nil {
		t.Fatalf("first Consume: %v", err)
	}
	// A replica whose clock runs up to replayMargin ahead still sees the
	// record as live, and refuses the replay.
	for _, ahead := range []time.Duration{time.Second, time.Minute, replayMargin - time.Second} {
		now = acceptableUntil.Add(ahead)
		if err := c.Consume("id-1", acceptableUntil); !errors.Is(err, crewsaml.ErrAssertionReplayed) {
			t.Errorf("Consume %v past the deadline = %v, want ErrAssertionReplayed", ahead, err)
		}
	}
	// Another IdP's assertion with the same ID is a different key.
	c.issuer = "https://other-idp"
	now = acceptableUntil.Add(-time.Second)
	if err := c.Consume("id-1", acceptableUntil); err != nil {
		t.Errorf("same ID from another IdP: %v", err)
	}
}
