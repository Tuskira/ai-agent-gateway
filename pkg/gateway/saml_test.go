package gateway

import (
	"bytes"
	"strings"
	"testing"

	"github.com/Tuskira/tusk-ai-secured-gateway/internal/config"
	"github.com/Tuskira/tusk-ai-secured-gateway/internal/dataplane/dptest"
	"github.com/Tuskira/tusk-ai-secured-gateway/pkg/store"
)

// noSSOStore is a store.Store without the optional SSOAssertionStore
// capability (the embedded interface hides the concrete store's methods).
type noSSOStore struct{ store.Store }

func TestNewSAMLServiceNeedsOneTimeUseStore(t *testing.T) {
	p := config.SAMLProvider{
		Name: "okta", IdPMetadataURL: "https://idp.example.com/metadata",
		ACSURL: "https://console.example.com/api/v1/auth/saml/okta/acs",
		Tenant: "acme", AllowedEmailDomains: []string{"example.com"},
	}
	key := bytes.Repeat([]byte{1}, 32)
	if _, err := newSAMLService([]config.SAMLProvider{p}, noSSOStore{dptest.New()}, key); err == nil ||
		!strings.Contains(err.Error(), "one-time assertion use") {
		t.Errorf("store without SSOAssertionStore: err = %v, want a startup refusal", err)
	}
	svc, err := newSAMLService([]config.SAMLProvider{p}, dptest.New(), key)
	if err != nil || len(svc.Providers()) != 1 {
		t.Errorf("store with SSOAssertionStore: %v, %v", svc, err)
	}
}
