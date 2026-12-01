package saml

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Tuskira/tusk-ai-secured-gateway/internal/auth/sso"
)

// An https login's state counts only from the __Host- cookie: a plain
// gw_saml cookie could have been planted over http by a sibling host, so
// an https state found in it is refused even though it opens. (A value
// sealed by another party cannot be minted without the master key, hence
// this internal test.)
func TestReadStateRefusesHTTPSStateInPlainCookie(t *testing.T) {
	sealer, err := sso.NewSealer(bytes.Repeat([]byte{1}, 32), sealInfo)
	if err != nil {
		t.Fatal(err)
	}
	s := &Service{sealer: sealer, now: time.Now}
	p := &Provider{Name: "okta"}
	st := loginState{Provider: "okta", RequestID: "id-1", Relay: "relay", ReturnTo: "/",
		ACSURL: "https://console.example.com/api/v1/auth/saml/okta/acs", Expires: time.Now().Add(time.Minute).Unix()}

	post := func(name string) error {
		v, err := sealer.Seal(st, name)
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest(http.MethodPost, st.ACSURL, strings.NewReader(url.Values{"RelayState": {"relay"}}.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.AddCookie(&http.Cookie{Name: name, Value: v})
		_ = r.ParseForm()
		_, err = s.readState(p, r)
		return err
	}
	if err := post(StateCookieSecure); err != nil {
		t.Fatalf("https state in the __Host- cookie: %v", err)
	}
	if err := post(StateCookiePlain); err == nil || !strings.Contains(err.Error(), "non-__Host-") {
		t.Fatalf("https state in the plain cookie: err = %v, want a refusal", err)
	}
}
