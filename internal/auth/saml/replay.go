package saml

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	crewsaml "github.com/crewjam/saml"
)

// ReplayStore records accepted assertions so each is accepted once, by any
// replica. store.SSOAssertionStore (pkg/store) satisfies it; this package
// does not import pkg/store.
type ReplayStore interface {
	ConsumeSSOAssertion(ctx context.Context, tenantID, provider, assertionKey string, expiresAt, now time.Time) (bool, error)
}

// errReplayStore marks a failure of the replay store itself (as opposed to
// a replayed assertion): the login is refused, but not charged to the IP.
var errReplayStore = errors.New("saml: replay store unavailable")

// replayCache adapts a ReplayStore to the library's AssertionReplayCache
// for one request: the library calls Consume after every other check
// passed, with the moment after which it would refuse the assertion anyway.
type replayCache struct {
	ctx      context.Context
	st       ReplayStore
	tenantID string
	provider string
	issuer   string
	now      func() time.Time
}

var _ crewsaml.AssertionReplayCache = (*replayCache)(nil)

// replayTimeout bounds one replay-store write.
const replayTimeout = 5 * time.Second

// Consume implements crewsaml.AssertionReplayCache. The key is IdP-scoped
// (the issuer's entity ID and the assertion ID, hashed to a fixed length).
func (c *replayCache) Consume(assertionID string, expiresAt time.Time) error {
	ctx, cancel := context.WithTimeout(c.ctx, replayTimeout)
	defer cancel()
	sum := sha256.Sum256([]byte(c.issuer + "\x00" + assertionID))
	fresh, err := c.st.ConsumeSSOAssertion(ctx, c.tenantID, c.provider, hex.EncodeToString(sum[:]), expiresAt, c.now())
	if err != nil {
		return fmt.Errorf("%w: %v", errReplayStore, err)
	}
	if !fresh {
		return crewsaml.ErrAssertionReplayed
	}
	return nil
}
