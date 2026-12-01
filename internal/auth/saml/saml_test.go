package saml_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/beevik/etree"
	crewsaml "github.com/crewjam/saml"
	"github.com/jonboulle/clockwork"
	dsig "github.com/russellhaering/goxmldsig"

	"github.com/Tuskira/tusk-ai-secured-gateway/internal/auth/saml"
	"github.com/Tuskira/tusk-ai-secured-gateway/internal/auth/saml/samltest"
	"github.com/Tuskira/tusk-ai-secured-gateway/internal/auth/sso"
	"github.com/Tuskira/tusk-ai-secured-gateway/internal/config"
	"github.com/Tuskira/tusk-ai-secured-gateway/internal/dataplane/dptest"
	"github.com/Tuskira/tusk-ai-secured-gateway/internal/netguard/netguardtest"
)

func init() { netguardtest.AllowLoopback() }

const (
	console   = "https://console.example.com"
	acsPath   = "/api/v1/auth/saml/okta/acs"
	tenantID  = "3b9d1c2e-4f5a-4b6c-8d7e-9f0a1b2c3d4e"
	otherHost = "https://other.example.com"
)

func masterKey() []byte { return bytes.Repeat([]byte{9}, 32) }

// countingTransport counts outbound requests.
type countingTransport struct{ n atomic.Int32 }

func (c *countingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	c.n.Add(1)
	return http.DefaultTransport.RoundTrip(r)
}

type rig struct {
	t     *testing.T
	idp   *samltest.IdP
	clock *clockwork.FakeClock
	svc   *saml.Service
	p     *saml.Provider
	cfg   config.SAMLProvider
	opts  saml.Options
	http  *countingTransport
}

func providerConfig(idp *samltest.IdP, mutate ...func(*config.SAMLProvider)) config.SAMLProvider {
	c := config.SAMLProvider{
		Name: "okta", DisplayName: "Okta", IdPMetadataURL: idp.MetadataURL(),
		ACSURL: console + acsPath, ACSURLs: []string{otherHost + acsPath},
		NameAttribute: "displayName",
		Tenant:        "acme", AllowedEmailDomains: []string{"example.com"},
	}
	for _, m := range mutate {
		m(&c)
	}
	return c
}

func newRig(t *testing.T, mutate ...func(*config.SAMLProvider)) *rig {
	t.Helper()
	r := &rig{t: t, clock: clockwork.NewFakeClockAt(time.Now().UTC().Truncate(time.Second)), http: &countingTransport{}}
	r.idp = samltest.New(t, r.clock.Now)
	r.cfg = providerConfig(r.idp, mutate...)
	r.opts = saml.Options{
		Clock: dsig.NewFakeClock(r.clock), Now: r.clock.Now, Replay: dptest.New(),
		HTTPClient: &http.Client{Transport: r.http, Timeout: 5 * time.Second},
	}
	r.build()
	return r
}

func (r *rig) build(extra ...config.SAMLProvider) {
	r.t.Helper()
	svc, err := saml.New(append([]config.SAMLProvider{r.cfg}, extra...), masterKey(), r.opts)
	if err != nil {
		r.t.Fatalf("New: %v", err)
	}
	r.svc = svc
	r.p, _ = svc.Provider(r.cfg.Name)
}

// begin starts a login from a request to origin and returns the IdP
// redirect URL and the state cookie.
func (r *rig) begin(origin, returnTo string, hdr ...string) (string, *http.Cookie) {
	r.t.Helper()
	return r.beginWith(r.p, origin, returnTo, hdr...)
}

func (r *rig) beginWith(p *saml.Provider, origin, returnTo string, hdr ...string) (string, *http.Cookie) {
	r.t.Helper()
	req := httptest.NewRequest(http.MethodGet, origin+"/api/v1/auth/saml/okta/start", nil)
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	u, c, err := r.svc.Begin(p, req, returnTo)
	if err != nil {
		r.t.Fatalf("Begin: %v", err)
	}
	return u, c
}

// post sends form to the ACS with cookie and runs Finish.
func (r *rig) post(form url.Values, cookies ...*http.Cookie) (*saml.Result, error) {
	r.t.Helper()
	req := httptest.NewRequest(http.MethodPost, console+acsPath, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	for _, c := range cookies {
		if c != nil {
			req.AddCookie(&http.Cookie{Name: c.Name, Value: c.Value})
		}
	}
	if err := req.ParseForm(); err != nil {
		r.t.Fatal(err)
	}
	return r.svc.Finish(r.p, req, tenantID)
}

var alice = samltest.User{NameID: "00u-alice", Emails: []string{"Alice@Example.com"},
	Attributes: map[string][]string{"displayName": {"Alice Liddell"}}}

// login runs Begin, the IdP and Finish.
func (r *rig) login(u samltest.User, o samltest.Opts) (*saml.Result, error) {
	r.t.Helper()
	authURL, cookie := r.begin(console, "/after")
	resp, relay := r.idp.Respond(r.t, authURL, u, o)
	return r.post(url.Values{"SAMLResponse": {resp}, "RelayState": {relay}}, cookie)
}

// wantCode asserts err is an *sso.Error with code and, when sentinel is
// set, that its cause is that library sentinel (so a test cannot pass for
// the wrong reason).
func wantCode(t *testing.T, err error, code string, sentinel error) {
	t.Helper()
	var se *sso.Error
	if !errors.As(err, &se) {
		t.Fatalf("error = %v, want an *sso.Error with code %q", err, code)
	}
	if se.Code != code {
		t.Fatalf("code = %q (%v), want %q", se.Code, se.Err, code)
	}
	t.Logf("refused %s: %v", se.Code, se.Err)
	if sentinel != nil && !errors.Is(se.Err, sentinel) {
		t.Fatalf("cause = %v, want %v", se.Err, sentinel)
	}
}

func TestNewRequiresReplayStoreAndKey(t *testing.T) {
	idp := samltest.New(t, nil)
	if _, err := saml.New([]config.SAMLProvider{providerConfig(idp)}, masterKey(), saml.Options{}); err == nil {
		t.Error("New without a replay store succeeded")
	}
	if _, err := saml.New(nil, []byte("short"), saml.Options{Replay: dptest.New()}); err == nil {
		t.Error("New with a short master key succeeded")
	}
}

func TestBeginAuthnRequestAndCookie(t *testing.T) {
	r := newRig(t)
	authURL, c := r.begin(console, "/x")
	if !strings.HasPrefix(authURL, r.idp.SSOURL+"?") {
		t.Fatalf("redirect = %s, want the IdP's HTTP-Redirect SSO URL", authURL)
	}
	u, _ := url.Parse(authURL)
	if u.Query().Has("SigAlg") || u.Query().Has("Signature") {
		t.Error("AuthnRequest is signed; v1 sends unsigned requests")
	}
	req, relay := samltest.AuthnRequest(t, authURL)
	if req.AssertionConsumerServiceURL != console+acsPath || req.ProtocolBinding != crewsaml.HTTPPostBinding ||
		req.Issuer == nil || req.Issuer.Value != console+"/api/v1/auth/saml/okta/metadata" || req.Destination != r.idp.SSOURL {
		t.Errorf("AuthnRequest = ACS %q binding %q issuer %+v destination %q", req.AssertionConsumerServiceURL, req.ProtocolBinding, req.Issuer, req.Destination)
	}
	if req.NameIDPolicy == nil || req.NameIDPolicy.Format == nil || *req.NameIDPolicy.Format != string(crewsaml.PersistentNameIDFormat) {
		t.Errorf("NameIDPolicy = %+v, want persistent", req.NameIDPolicy)
	}
	if len(relay) != 43 {
		t.Errorf("RelayState length = %d, want 43", len(relay))
	}
	if c.Name != saml.StateCookieSecure || !c.Secure || !c.HttpOnly || c.Path != "/" || c.Domain != "" ||
		c.SameSite != http.SameSiteNoneMode || c.MaxAge != 600 {
		t.Errorf("cookie = %+v, want __Host-gw_saml Secure HttpOnly Path=/ SameSite=None MaxAge=600", c)
	}
	if s := c.String(); !strings.Contains(s, "SameSite=None") || !strings.Contains(s, "Secure") {
		t.Errorf("Set-Cookie = %s", s)
	}

	// The ACS is chosen by the host the login started on.
	authURL, _ = r.begin(otherHost, "/")
	if req, _ := samltest.AuthnRequest(t, authURL); req.AssertionConsumerServiceURL != otherHost+acsPath {
		t.Errorf("ACS for other host = %s", req.AssertionConsumerServiceURL)
	}
	authURL, _ = r.begin("https://unknown.example.com", "/", "X-Forwarded-Host", "other.example.com")
	if req, _ := samltest.AuthnRequest(t, authURL); req.AssertionConsumerServiceURL != otherHost+acsPath {
		t.Errorf("ACS via X-Forwarded-Host = %s", req.AssertionConsumerServiceURL)
	}
	authURL, _ = r.begin("https://unknown.example.com", "/")
	if req, _ := samltest.AuthnRequest(t, authURL); req.AssertionConsumerServiceURL != console+acsPath {
		t.Errorf("ACS for an unknown host = %s, want the first", req.AssertionConsumerServiceURL)
	}
}

func TestBeginNameIDFormats(t *testing.T) {
	for format, want := range map[string]string{
		config.SAMLNameIDEmail: string(crewsaml.EmailAddressNameIDFormat), config.SAMLNameIDUnspecified: string(crewsaml.UnspecifiedNameIDFormat),
	} {
		r := newRig(t, func(c *config.SAMLProvider) { c.NameIDFormat = format })
		authURL, _ := r.begin(console, "/")
		req, _ := samltest.AuthnRequest(t, authURL)
		if req.NameIDPolicy == nil || req.NameIDPolicy.Format == nil || *req.NameIDPolicy.Format != want {
			t.Errorf("%s: NameIDPolicy = %+v, want %s", format, req.NameIDPolicy, want)
		}
	}
}

func TestBeginPlainHTTPLoopbackCookie(t *testing.T) {
	r := newRig(t, func(c *config.SAMLProvider) { c.ACSURL, c.ACSURLs = "http://127.0.0.1:18081"+acsPath, nil })
	_, c := r.begin("http://127.0.0.1:18081", "/")
	if c.Name != saml.StateCookiePlain || c.Secure || !c.HttpOnly || c.Path != "/" || c.SameSite != 0 {
		t.Errorf("cookie = %+v, want gw_saml HttpOnly, not Secure, no SameSite", c)
	}
	if s := c.String(); strings.Contains(s, "SameSite") {
		t.Errorf("Set-Cookie = %s, want no SameSite attribute", s)
	}
}

func TestClearStateCookies(t *testing.T) {
	cs := saml.ClearStateCookies()
	if len(cs) != 2 {
		t.Fatalf("ClearStateCookies = %d cookies", len(cs))
	}
	sec, plain := cs[0], cs[1]
	if sec.Name != saml.StateCookieSecure || !sec.Secure || sec.SameSite != http.SameSiteNoneMode || sec.MaxAge >= 0 || sec.Path != "/" {
		t.Errorf("secure clear = %+v", sec)
	}
	if plain.Name != saml.StateCookiePlain || plain.Secure || plain.SameSite != 0 || plain.MaxAge >= 0 || plain.Path != "/" {
		t.Errorf("plain clear = %+v", plain)
	}
}

func TestBeginIdPWithoutRedirectBinding(t *testing.T) {
	r := newRig(t)
	r.idp.SetNoRedirectBinding(true)
	req := httptest.NewRequest(http.MethodGet, console+"/start", nil)
	_, _, err := r.svc.Begin(r.p, req, "/")
	wantCode(t, err, sso.CodeProvider, nil)
}

func TestFinishHappyPath(t *testing.T) {
	for name, o := range map[string]samltest.Opts{
		"signed assertion": {},
		"signed response":  {SignResponse: true, NoAssertionSignature: true},
		"both signed":      {SignResponse: true},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			res, err := r.login(alice, o)
			if err != nil {
				t.Fatalf("Finish: %v", err)
			}
			id := res.Identity
			if id.Provider != "okta" || id.Issuer != r.idp.EntityID || id.Subject != "00u-alice" ||
				id.Email != "alice@example.com" || id.EmailVerified || id.Name != "Alice Liddell" || res.ReturnTo != "/after" {
				t.Errorf("result = %+v %+v", res, id)
			}
		})
	}
}

func TestPolicy(t *testing.T) {
	r := newRig(t, func(c *config.SAMLProvider) {
		c.Provision, c.JITRole, c.AllowPlatformAdmin, c.SessionMax = "jit", "admin", true, time.Hour
	})
	pol := r.p.Policy()
	if pol != (sso.Policy{Protocol: "saml", Provider: "okta", TenantRef: "acme", Provision: "jit", JITRole: "admin",
		AllowPlatformAdmin: true, VerifiedEmailRequired: false, SessionMax: time.Hour}) {
		t.Errorf("Policy = %+v", pol)
	}

	// trust_email_attribute vouches for the address.
	r = newRig(t, func(c *config.SAMLProvider) { c.TrustEmailAttribute = true })
	if !r.p.Policy().VerifiedEmailRequired {
		t.Error("trust_email_attribute: VerifiedEmailRequired = false")
	}
	res, err := r.login(alice, samltest.Opts{})
	if err != nil || !res.Identity.EmailVerified {
		t.Errorf("trust_email_attribute: result = %+v, %v; want EmailVerified", res, err)
	}
}

func TestFinishSignatureChecks(t *testing.T) {
	otherKey, otherCert := samltest.NewKeyPair(t, time.Now())
	cases := []struct {
		name     string
		o        samltest.Opts
		sentinel error
	}{
		{"unsigned response and assertion", samltest.Opts{NoAssertionSignature: true}, nil},
		{"signed by a key not in metadata", samltest.Opts{SignKey: otherKey, SignCert: otherCert}, crewsaml.ErrUntrustedCertificate},
		{"response signed by a key not in metadata", samltest.Opts{SignResponse: true, SignKey: otherKey, SignCert: otherCert}, crewsaml.ErrUntrustedCertificate},
		{"email edited after signing", samltest.Opts{Tamper: func(resp *etree.Element) {
			v := resp.FindElement(".//AttributeValue")
			v.SetText("mallory@example.com")
		}}, crewsaml.ErrInvalidSignature},
		{"email edited in a signed response", samltest.Opts{SignResponse: true, NoAssertionSignature: true, Tamper: func(resp *etree.Element) {
			resp.FindElement(".//AttributeValue").SetText("mallory@example.com")
		}}, crewsaml.ErrInvalidSignature},
		{"sha1 refused by default", samltest.Opts{SHA1: true}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			res, err := r.login(alice, tc.o)
			if err == nil {
				t.Fatalf("accepted: %+v", res.Identity)
			}
			wantCode(t, err, sso.CodeToken, tc.sentinel)
		})
	}

	t.Run("sha1 accepted with allow_sha1_signatures", func(t *testing.T) {
		r := newRig(t, func(c *config.SAMLProvider) { c.AllowSHA1Signatures = true })
		if _, err := r.login(alice, samltest.Opts{SHA1: true}); err != nil {
			t.Fatalf("Finish: %v", err)
		}
	})
}

// forged returns a copy of the signed assertion inside resp with its
// signature removed and the email changed: what an attacker holding one
// valid response would inject.
func forged(resp *etree.Element) (real, fake *etree.Element) {
	real = resp.FindElement("./Assertion")
	fake = real.Copy()
	if sig := fake.FindElement("./Signature"); sig != nil {
		fake.RemoveChild(sig)
	}
	fake.FindElement(".//AttributeValue").SetText("mallory@example.com")
	fake.FindElement(".//NameID").SetText("00u-mallory")
	return real, fake
}

// Signature wrapping: whatever the layout, the identity is the signed one
// or the response is refused -- never the forged one.
func TestFinishSignatureWrapping(t *testing.T) {
	cases := map[string]samltest.Opts{
		// XSW #1: the signed assertion is hidden in <Extensions>, and an
		// unsigned forged assertion is put where it is read.
		"signed assertion moved to Extensions": {Tamper: func(resp *etree.Element) {
			real, fake := forged(resp)
			resp.RemoveChild(real)
			ext := etree.NewElement("samlp:Extensions")
			ext.AddChild(real)
			resp.InsertChildAt(1, ext)
			resp.AddChild(fake)
		}},
		// XSW #1b: the forged assertion carries the real signature, and the
		// real assertion is hidden inside it.
		"forged assertion carrying the real signature": {Tamper: func(resp *etree.Element) {
			real, fake := forged(resp)
			resp.RemoveChild(real)
			fake.InsertChildAt(1, real.FindElement("./Signature").Copy())
			fake.AddChild(real)
			resp.AddChild(fake)
		}},
		// XSW #2: a forged assertion next to the real one in an unsigned
		// response.
		"forged assertion before the signed one": {Tamper: func(resp *etree.Element) {
			real, fake := forged(resp)
			resp.RemoveChild(real)
			resp.AddChild(fake)
			resp.AddChild(real)
		}},
		// XSW #2b: a forged assertion added to a signed response.
		"forged assertion added to a signed response": {SignResponse: true, Tamper: func(resp *etree.Element) {
			real, fake := forged(resp)
			resp.RemoveChild(real)
			resp.AddChild(fake)
			resp.AddChild(real)
		}},
		// The signed response is wrapped in a forged unsigned one.
		"signed response wrapped in a forged one": {SignResponse: true, NoAssertionSignature: true, Tamper: func(resp *etree.Element) {
			_, fake := forged(resp)
			inner := resp.Copy()
			for _, c := range resp.ChildElements() {
				if c.Tag == "Assertion" || c.Tag == "Signature" {
					resp.RemoveChild(c)
				}
			}
			ext := etree.NewElement("samlp:Extensions")
			ext.AddChild(inner)
			resp.InsertChildAt(1, ext)
			resp.AddChild(fake)
		}},
	}
	for name, o := range cases {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			res, err := r.login(alice, o)
			if err == nil {
				if res.Identity.Email != "alice@example.com" || res.Identity.Subject != "00u-alice" {
					t.Fatalf("forged identity accepted: %+v", res.Identity)
				}
				t.Logf("accepted the signed identity %s", res.Identity.Email)
				return
			}
			wantCode(t, err, sso.CodeToken, nil)
		})
	}
}

func TestFinishConditions(t *testing.T) {
	setExpiry := func(d time.Duration) func(*crewsaml.Assertion) {
		return func(a *crewsaml.Assertion) {
			a.Conditions.NotOnOrAfter = a.IssueInstant.Add(d)
			a.Subject.SubjectConfirmations[0].SubjectConfirmationData.NotOnOrAfter = a.IssueInstant.Add(d)
		}
	}
	setNotBefore := func(d time.Duration) func(*crewsaml.Assertion) {
		return func(a *crewsaml.Assertion) { a.Conditions.NotBefore = a.IssueInstant.Add(d) }
	}
	cases := []struct {
		name     string
		o        samltest.Opts
		sentinel error // nil = accepted
	}{
		{"audience is another SP", samltest.Opts{Assertion: func(a *crewsaml.Assertion) {
			a.Conditions.AudienceRestrictions[0].Audience.Value = "https://other-sp.example.com"
		}}, crewsaml.ErrAudienceMismatch},
		{"no audience restriction", samltest.Opts{Assertion: func(a *crewsaml.Assertion) {
			a.Conditions.AudienceRestrictions = nil
		}}, crewsaml.ErrAudienceMismatch},
		{"NotOnOrAfter 1s past (within skew)", samltest.Opts{Assertion: setExpiry(-time.Second)}, nil},
		{"NotOnOrAfter 181s past", samltest.Opts{Assertion: setExpiry(-181 * time.Second)}, crewsaml.ErrExpired},
		{"NotBefore 100s ahead (within skew)", samltest.Opts{Assertion: setNotBefore(100 * time.Second)}, nil},
		{"NotBefore 200s ahead", samltest.Opts{Assertion: setNotBefore(200 * time.Second)}, crewsaml.ErrNotYetValid},
		{"assertion IssueInstant 91s old", samltest.Opts{Assertion: func(a *crewsaml.Assertion) {
			a.IssueInstant = a.IssueInstant.Add(-91 * time.Second)
		}}, crewsaml.ErrExpired},
		{"response IssueInstant 91s old", samltest.Opts{Response: func(rp *crewsaml.Response) {
			rp.IssueInstant = rp.IssueInstant.Add(-91 * time.Second)
		}}, crewsaml.ErrExpired},
		{"assertion IssueInstant 181s ahead", samltest.Opts{Assertion: func(a *crewsaml.Assertion) {
			a.IssueInstant = a.IssueInstant.Add(181 * time.Second)
		}}, crewsaml.ErrNotYetValid},
		{"issuer is another IdP", samltest.Opts{Assertion: func(a *crewsaml.Assertion) {
			a.Issuer.Value = "https://evil.example.com"
		}}, crewsaml.ErrIssuerMismatch},
		{"no AuthnStatement", samltest.Opts{Assertion: func(a *crewsaml.Assertion) { a.AuthnStatements = nil }}, crewsaml.ErrMissingElement},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			res, err := r.login(alice, tc.o)
			if tc.sentinel == nil {
				if err != nil {
					t.Fatalf("Finish: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("accepted: %+v", res.Identity)
			}
			wantCode(t, err, sso.CodeToken, tc.sentinel)
		})
	}
}

func TestFinishBindingToThisBrowser(t *testing.T) {
	t.Run("InResponseTo of another login", func(t *testing.T) {
		r := newRig(t)
		mineURL, mine := r.begin(console, "/")
		_, mineRelay := samltest.AuthnRequest(t, mineURL)
		// A second login, as in another cookie jar: its response is posted
		// with the first browser's cookie and relay state.
		theirURL, _ := r.begin(console, "/")
		resp, _ := r.idp.Respond(t, theirURL, alice, samltest.Opts{})
		_, err := r.post(url.Values{"SAMLResponse": {resp}, "RelayState": {mineRelay}}, mine)
		wantCode(t, err, sso.CodeToken, crewsaml.ErrRequestIDMismatch)
	})
	t.Run("unsolicited (no InResponseTo)", func(t *testing.T) {
		r := newRig(t)
		_, err := r.login(alice, samltest.Opts{
			Response: func(rp *crewsaml.Response) { rp.InResponseTo = "" },
			Assertion: func(a *crewsaml.Assertion) {
				a.Subject.SubjectConfirmations[0].SubjectConfirmationData.InResponseTo = ""
			},
		})
		wantCode(t, err, sso.CodeToken, crewsaml.ErrRequestIDMismatch)
	})
	t.Run("RelayState mismatch", func(t *testing.T) {
		r := newRig(t)
		authURL, c := r.begin(console, "/")
		resp, _ := r.idp.Respond(t, authURL, alice, samltest.Opts{})
		_, err := r.post(url.Values{"SAMLResponse": {resp}, "RelayState": {"forged"}}, c)
		wantCode(t, err, sso.CodeState, nil)
		_, err = r.post(url.Values{"SAMLResponse": {resp}}, c)
		wantCode(t, err, sso.CodeState, nil)
	})
	t.Run("RelayState only in the query string", func(t *testing.T) {
		r := newRig(t)
		authURL, c := r.begin(console, "/")
		resp, relay := r.idp.Respond(t, authURL, alice, samltest.Opts{})
		req := httptest.NewRequest(http.MethodPost, console+acsPath+"?RelayState="+url.QueryEscape(relay),
			strings.NewReader(url.Values{"SAMLResponse": {resp}}.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.AddCookie(&http.Cookie{Name: c.Name, Value: c.Value})
		_ = req.ParseForm()
		_, err := r.svc.Finish(r.p, req, tenantID)
		wantCode(t, err, sso.CodeState, nil)
	})
	t.Run("no cookie", func(t *testing.T) {
		r := newRig(t)
		authURL, _ := r.begin(console, "/")
		resp, relay := r.idp.Respond(t, authURL, alice, samltest.Opts{})
		_, err := r.post(url.Values{"SAMLResponse": {resp}, "RelayState": {relay}})
		wantCode(t, err, sso.CodeState, nil)
	})
	t.Run("cookie of another provider", func(t *testing.T) {
		r := newRig(t)
		two := providerConfig(r.idp, func(c *config.SAMLProvider) {
			c.Name, c.ACSURL, c.ACSURLs = "two", console+"/api/v1/auth/saml/two/acs", nil
		})
		r.build(two)
		p2, _ := r.svc.Provider("two")
		authURL, c := r.beginWith(p2, console, "/")
		resp, relay := r.idp.Respond(t, authURL, alice, samltest.Opts{})
		_, err := r.post(url.Values{"SAMLResponse": {resp}, "RelayState": {relay}}, c)
		wantCode(t, err, sso.CodeState, nil)
	})
	t.Run("cookie sealed under another name", func(t *testing.T) {
		r := newRig(t)
		authURL, c := r.begin(console, "/")
		resp, relay := r.idp.Respond(t, authURL, alice, samltest.Opts{})
		_, err := r.post(url.Values{"SAMLResponse": {resp}, "RelayState": {relay}}, &http.Cookie{Name: saml.StateCookiePlain, Value: c.Value})
		wantCode(t, err, sso.CodeState, nil)
	})
	t.Run("expired state", func(t *testing.T) {
		r := newRig(t)
		authURL, c := r.begin(console, "/")
		resp, relay := r.idp.Respond(t, authURL, alice, samltest.Opts{})
		r.clock.Advance(10*time.Minute + time.Second)
		_, err := r.post(url.Values{"SAMLResponse": {resp}, "RelayState": {relay}}, c)
		wantCode(t, err, sso.CodeState, nil)
	})
}

func TestFinishDestinationAndRecipient(t *testing.T) {
	cases := map[string]samltest.Opts{
		"Destination is the other ACS": {SignResponse: true, Response: func(rp *crewsaml.Response) {
			rp.Destination = otherHost + acsPath
		}},
		"Destination elsewhere (unsigned response)": {Response: func(rp *crewsaml.Response) {
			rp.Destination = "https://evil.example.com" + acsPath
		}},
		"Recipient is the other ACS": {Assertion: func(a *crewsaml.Assertion) {
			a.Subject.SubjectConfirmations[0].SubjectConfirmationData.Recipient = otherHost + acsPath
		}},
	}
	for name, o := range cases {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			_, err := r.login(alice, o)
			wantCode(t, err, sso.CodeToken, crewsaml.ErrDestinationMismatch)
		})
	}
	t.Run("signed response without Destination", func(t *testing.T) {
		r := newRig(t)
		_, err := r.login(alice, samltest.Opts{SignResponse: true, Response: func(rp *crewsaml.Response) { rp.Destination = "" }})
		wantCode(t, err, sso.CodeToken, crewsaml.ErrDestinationMismatch)
	})
}

// A login started on the second ACS host (directly, or behind a proxy that
// sets X-Forwarded-Host, as the detection console does) completes: Finish
// checks Destination and Recipient against the ACS sealed in the cookie,
// not the first configured one.
func TestFinishThroughOtherACSHost(t *testing.T) {
	for name, start := range map[string][]string{
		"direct":           {otherHost},
		"X-Forwarded-Host": {"https://unknown.example.com", "X-Forwarded-Host", "other.example.com"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			authURL, c := r.begin(start[0], "/after", start[1:]...)
			resp, relay := r.idp.Respond(t, authURL, alice, samltest.Opts{SignResponse: true})
			raw, err := base64.StdEncoding.DecodeString(resp)
			if err != nil {
				t.Fatal(err)
			}
			var got crewsaml.Response
			if err := xml.Unmarshal(raw, &got); err != nil {
				t.Fatal(err)
			}
			if got.Destination != otherHost+acsPath || got.Assertion == nil ||
				got.Assertion.Subject.SubjectConfirmations[0].SubjectConfirmationData.Recipient != otherHost+acsPath {
				t.Fatalf("IdP answered Destination %q; want both Destination and Recipient %s", got.Destination, otherHost+acsPath)
			}
			res, err := r.post(url.Values{"SAMLResponse": {resp}, "RelayState": {relay}}, c)
			if err != nil {
				t.Fatalf("Finish: %v", err)
			}
			if res.Identity.Subject != "00u-alice" || res.Identity.Email != "alice@example.com" || res.ReturnTo != "/after" {
				t.Errorf("result = %+v %+v", res, res.Identity)
			}
		})
	}
}

func TestFinishReplay(t *testing.T) {
	r := newRig(t)
	authURL, c := r.begin(console, "/")
	resp, relay := r.idp.Respond(t, authURL, alice, samltest.Opts{})
	form := url.Values{"SAMLResponse": {resp}, "RelayState": {relay}}
	if _, err := r.post(form, c); err != nil {
		t.Fatalf("first use: %v", err)
	}
	// The same response with the same (captured) state cookie is refused.
	_, err := r.post(form, c)
	wantCode(t, err, sso.CodeToken, crewsaml.ErrAssertionReplayed)

	// Another Service (another replica) sharing the store refuses it too.
	other, err := saml.New([]config.SAMLProvider{r.cfg}, masterKey(), r.opts)
	if err != nil {
		t.Fatal(err)
	}
	p2, _ := other.Provider("okta")
	req := httptest.NewRequest(http.MethodPost, console+acsPath, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(&http.Cookie{Name: c.Name, Value: c.Value})
	_ = req.ParseForm()
	_, err = other.Finish(p2, req, tenantID)
	wantCode(t, err, sso.CodeToken, crewsaml.ErrAssertionReplayed)
}

type failingReplay struct{}

func (failingReplay) ConsumeSSOAssertion(context.Context, string, string, string, time.Time, time.Time) (bool, error) {
	return false, errors.New("database is down")
}

func TestFinishReplayStoreDown(t *testing.T) {
	r := newRig(t)
	r.opts.Replay = failingReplay{}
	r.build()
	_, err := r.login(alice, samltest.Opts{})
	wantCode(t, err, sso.CodeProvider, nil)
}

func TestFinishRefusesOtherBindings(t *testing.T) {
	for _, field := range []string{"SAMLart", "SigAlg", "Signature"} {
		t.Run(field, func(t *testing.T) {
			r := newRig(t)
			authURL, c := r.begin(console, "/")
			resp, relay := r.idp.Respond(t, authURL, alice, samltest.Opts{})
			before := r.http.n.Load()
			form := url.Values{"SAMLResponse": {resp}, "RelayState": {relay}, field: {"AAQAAMh48/1oXIM+sDo7Dh2qMp1HM4IF5DaRNmDj6RdUmllwn9jJHyEgIi8="}}
			_, err := r.post(form, c)
			wantCode(t, err, sso.CodeToken, nil)
			if n := r.http.n.Load() - before; n != 0 {
				t.Errorf("%d outbound requests during the ACS, want 0", n)
			}
		})
	}
}

func TestFinishMalformed(t *testing.T) {
	r := newRig(t)
	authURL, c := r.begin(console, "/")
	_, relay := r.idp.Respond(t, authURL, alice, samltest.Opts{})
	for name, v := range map[string]string{
		"empty": "", "not base64": "%%%", "not xml": base64.StdEncoding.EncodeToString([]byte("hello")),
	} {
		_, err := r.post(url.Values{"SAMLResponse": {v}, "RelayState": {relay}}, c)
		var se *sso.Error
		if !errors.As(err, &se) || se.Code != sso.CodeToken {
			t.Errorf("%s: error = %v, want token", name, err)
		}
	}
}

func TestFinishWrappedBase64(t *testing.T) {
	r := newRig(t)
	authURL, c := r.begin(console, "/")
	resp, relay := r.idp.Respond(t, authURL, alice, samltest.Opts{})
	var b strings.Builder
	for i := 0; i < len(resp); i += 76 {
		b.WriteString(resp[i:min(i+76, len(resp))])
		b.WriteString("\r\n")
	}
	if _, err := r.post(url.Values{"SAMLResponse": {b.String()}, "RelayState": {relay}}, c); err != nil {
		t.Fatalf("wrapped base64: %v", err)
	}
}

func TestFinishEncryptedAssertionRefused(t *testing.T) {
	r := newRig(t)
	_, err := r.login(alice, samltest.Opts{Encrypt: true})
	wantCode(t, err, sso.CodeToken, nil)
	_, err = r.login(alice, samltest.Opts{Encrypt: true, SignResponse: true})
	wantCode(t, err, sso.CodeToken, nil)
}

func TestFinishIdPStatus(t *testing.T) {
	r := newRig(t)
	_, err := r.login(alice, samltest.Opts{Status: "urn:oasis:names:tc:SAML:2.0:status:Responder", SignResponse: true})
	wantCode(t, err, sso.CodeProvider, nil)
}

func TestFinishSubject(t *testing.T) {
	transient := string(crewsaml.TransientNameIDFormat)
	t.Run("transient NameID", func(t *testing.T) {
		r := newRig(t)
		_, err := r.login(samltest.User{NameID: "tmp-1", NameIDFormat: transient, Emails: []string{"alice@example.com"}}, samltest.Opts{})
		wantCode(t, err, sso.CodeToken, nil)
		if !strings.Contains(err.Error(), "transient") {
			t.Errorf("error = %v", err)
		}
	})
	t.Run("transient NameID with subject_attribute", func(t *testing.T) {
		r := newRig(t, func(c *config.SAMLProvider) { c.SubjectAttribute = "uid" })
		res, err := r.login(samltest.User{NameID: "tmp-1", NameIDFormat: transient, Emails: []string{"alice@example.com"},
			Attributes: map[string][]string{"uid": {"alice-42"}}}, samltest.Opts{})
		if err != nil || res.Identity.Subject != "alice-42" {
			t.Fatalf("result = %+v, %v", res, err)
		}
	})
	t.Run("subject_attribute missing", func(t *testing.T) {
		r := newRig(t, func(c *config.SAMLProvider) { c.SubjectAttribute = "uid" })
		_, err := r.login(alice, samltest.Opts{})
		wantCode(t, err, sso.CodeToken, nil)
	})
	t.Run("subject_attribute multi-valued", func(t *testing.T) {
		r := newRig(t, func(c *config.SAMLProvider) { c.SubjectAttribute = "uid" })
		_, err := r.login(samltest.User{NameID: "x", Emails: []string{"alice@example.com"},
			Attributes: map[string][]string{"uid": {"a", "b"}}}, samltest.Opts{})
		wantCode(t, err, sso.CodeToken, nil)
	})
	// Without subject_attribute the NameID keys the identity link, so a
	// NameID that may be the user's mutable address (emailAddress,
	// unspecified, or no Format at all, which means unspecified) is refused
	// unless name_id_format asks for exactly that format.
	email, unspec := string(crewsaml.EmailAddressNameIDFormat), string(crewsaml.UnspecifiedNameIDFormat)
	noFormat := samltest.Opts{Assertion: func(a *crewsaml.Assertion) { a.Subject.NameID.Format = "" }}
	for name, tc := range map[string]struct {
		configured string
		format     string
		opts       samltest.Opts
		ok         bool
	}{
		"default, emailAddress NameID":    {format: email},
		"default, unspecified NameID":     {format: unspec},
		"default, NameID without Format":  {opts: noFormat},
		"email, emailAddress NameID":      {configured: config.SAMLNameIDEmail, format: email, ok: true},
		"email, unspecified NameID":       {configured: config.SAMLNameIDEmail, format: unspec},
		"email, persistent NameID":        {configured: config.SAMLNameIDEmail, ok: true},
		"unspecified, unspecified NameID": {configured: config.SAMLNameIDUnspecified, format: unspec, ok: true},
		"unspecified, NameID w/o Format":  {configured: config.SAMLNameIDUnspecified, opts: noFormat, ok: true},
		"unspecified, emailAddress":       {configured: config.SAMLNameIDUnspecified, format: email},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, func(c *config.SAMLProvider) { c.NameIDFormat = tc.configured })
			res, err := r.login(samltest.User{NameID: "alice@example.com", NameIDFormat: tc.format, Emails: []string{"alice@example.com"}}, tc.opts)
			if tc.ok {
				if err != nil || res.Identity.Subject != "alice@example.com" {
					t.Fatalf("result = %+v, %v", res, err)
				}
				return
			}
			wantCode(t, err, sso.CodeToken, nil)
			if !strings.Contains(err.Error(), "NameID format") {
				t.Errorf("error = %v", err)
			}
		})
	}
	t.Run("emailAddress NameID with subject_attribute", func(t *testing.T) {
		r := newRig(t, func(c *config.SAMLProvider) { c.SubjectAttribute = "uid" })
		res, err := r.login(samltest.User{NameID: "alice@example.com", NameIDFormat: email, Emails: []string{"alice@example.com"},
			Attributes: map[string][]string{"uid": {"alice-42"}}}, samltest.Opts{})
		if err != nil || res.Identity.Subject != "alice-42" {
			t.Fatalf("result = %+v, %v", res, err)
		}
	})
	t.Run("missing NameID", func(t *testing.T) {
		r := newRig(t)
		_, err := r.login(samltest.User{NameID: "-", Emails: []string{"alice@example.com"}}, samltest.Opts{})
		wantCode(t, err, sso.CodeToken, nil)
	})
	t.Run("NameID too long", func(t *testing.T) {
		r := newRig(t)
		_, err := r.login(samltest.User{NameID: strings.Repeat("n", 513), Emails: []string{"alice@example.com"}}, samltest.Opts{})
		wantCode(t, err, sso.CodeToken, nil)
	})
}

func TestFinishEmail(t *testing.T) {
	cases := []struct {
		name   string
		emails []string
		cfg    func(*config.SAMLProvider)
		code   string
		want   string
	}{
		{"missing", nil, nil, sso.CodeDomain, ""},
		{"two values", []string{"alice@example.com", "a2@example.com"}, nil, sso.CodeDomain, ""},
		{"empty value", []string{""}, nil, sso.CodeDomain, ""},
		{"domain not allowed", []string{"alice@evil.com"}, nil, sso.CodeDomain, ""},
		{"subdomain not allowed", []string{"alice@sub.example.com"}, nil, sso.CodeDomain, ""},
		{"malformed", []string{"alice"}, nil, sso.CodeDomain, ""},
		{"uppercase is lowercased", []string{"ALICE@EXAMPLE.COM"}, nil, "", "alice@example.com"},
		{"uri attribute name", nil, func(c *config.SAMLProvider) {
			c.EmailAttribute = "http://schemas.xmlsoap.org/ws/2005/05/identity/claims/emailaddress"
		}, "", "alice@example.com"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var mut []func(*config.SAMLProvider)
			if tc.cfg != nil {
				mut = append(mut, tc.cfg)
			}
			r := newRig(t, mut...)
			u := samltest.User{NameID: "00u-alice", Emails: tc.emails}
			if tc.cfg != nil {
				u.Attributes = map[string][]string{"http://schemas.xmlsoap.org/ws/2005/05/identity/claims/emailaddress": {"Alice@example.com"}}
			}
			res, err := r.login(u, samltest.Opts{})
			if tc.code != "" {
				wantCode(t, err, tc.code, nil)
				return
			}
			if err != nil || res.Identity.Email != tc.want {
				t.Fatalf("result = %+v, %v; want email %s", res, err, tc.want)
			}
		})
	}
}

func TestMetadataCacheAndRefresh(t *testing.T) {
	r := newRig(t)
	r.begin(console, "/")
	r.begin(console, "/")
	if n := r.idp.MetadataHits(); n != 1 {
		t.Fatalf("metadata fetched %d times for two logins, want 1", n)
	}
	r.clock.Advance(61 * time.Minute)
	r.begin(console, "/")
	if n := r.idp.MetadataHits(); n != 2 {
		t.Fatalf("metadata fetched %d times after the TTL, want 2", n)
	}
	// A failed refresh keeps the previous metadata in use, and is retried
	// no sooner than 5s later.
	r.idp.SetFailMetadata(true)
	r.clock.Advance(61 * time.Minute)
	if _, err := r.login(alice, samltest.Opts{}); err != nil {
		t.Fatalf("login with stale metadata: %v", err)
	}
	hits := r.idp.MetadataHits()
	r.begin(console, "/")
	if n := r.idp.MetadataHits(); n != hits {
		t.Errorf("refetched %d times within the retry window", n-hits)
	}
	r.clock.Advance(6 * time.Second)
	r.idp.SetFailMetadata(false)
	r.begin(console, "/")
	if n := r.idp.MetadataHits(); n != hits+1 {
		t.Errorf("metadata hits = %d after the retry window, want %d", n, hits+1)
	}
}

func TestMetadataUnavailable(t *testing.T) {
	r := newRig(t)
	r.idp.SetFailMetadata(true)
	req := httptest.NewRequest(http.MethodGet, console+"/start", nil)
	_, _, err := r.svc.Begin(r.p, req, "/")
	wantCode(t, err, sso.CodeProvider, nil)

	r2 := newRig(t)
	r2.idp.SetMetadataBody(append([]byte("<x>"), bytes.Repeat([]byte("a"), 1<<20)...))
	_, _, err = r2.svc.Begin(r2.p, req, "/")
	wantCode(t, err, sso.CodeProvider, nil)
	if !strings.Contains(err.Error(), "1 MiB") {
		t.Errorf("error = %v, want the size limit", err)
	}
}

func TestMetadataKeyRotation(t *testing.T) {
	r := newRig(t)
	if _, err := r.login(alice, samltest.Opts{}); err != nil {
		t.Fatal(err)
	}
	r.clock.Advance(6 * time.Minute)
	authURL, c := r.begin(console, "/")
	hits := r.idp.MetadataHits()
	r.idp.Rotate(t)
	resp, relay := r.idp.Respond(t, authURL, alice, samltest.Opts{})
	if _, err := r.post(url.Values{"SAMLResponse": {resp}, "RelayState": {relay}}, c); err != nil {
		t.Fatalf("login after key rotation: %v", err)
	}
	if n := r.idp.MetadataHits() - hits; n != 1 {
		t.Errorf("forced refetches = %d, want exactly 1", n)
	}

	// Fresh metadata (under 5 minutes old) is not refetched on a bad
	// signature: an attacker cannot make the gateway hammer the IdP.
	otherKey, otherCert := samltest.NewKeyPair(t, time.Now())
	hits = r.idp.MetadataHits()
	_, err := r.login(alice, samltest.Opts{SignKey: otherKey, SignCert: otherCert})
	wantCode(t, err, sso.CodeToken, nil)
	if n := r.idp.MetadataHits() - hits; n != 0 {
		t.Errorf("refetched %d times for a bad signature on fresh metadata", n)
	}
}

func TestStaticMetadata(t *testing.T) {
	idp := samltest.New(t, nil)
	mk := func(edit func(*config.SAMLProvider)) error {
		c := providerConfig(idp, func(c *config.SAMLProvider) { c.IdPMetadataURL = "" })
		edit(&c)
		_, err := saml.New([]config.SAMLProvider{c}, masterKey(), saml.Options{Replay: dptest.New()})
		return err
	}
	md := idp.MetadataXML()
	if err := mk(func(c *config.SAMLProvider) { c.IdPMetadataXML = md }); err != nil {
		t.Errorf("inline metadata: %v", err)
	}
	if err := mk(func(c *config.SAMLProvider) { c.IdPMetadataXML = md; c.IdPEntityID = idp.EntityID }); err != nil {
		t.Errorf("inline metadata pinned to its entity: %v", err)
	}
	if err := mk(func(c *config.SAMLProvider) { c.IdPMetadataXML = md; c.IdPEntityID = "https://other-idp" }); err == nil {
		t.Error("metadata naming another entity than idp_entity_id was accepted")
	}
	agg := `<EntitiesDescriptor xmlns="urn:oasis:names:tc:SAML:2.0:metadata">` +
		strings.TrimPrefix(md, xml.Header) + `</EntitiesDescriptor>`
	if err := mk(func(c *config.SAMLProvider) { c.IdPMetadataXML = agg }); err == nil || !strings.Contains(err.Error(), "idp_entity_id") {
		t.Errorf("aggregate without idp_entity_id: %v", err)
	}
	if err := mk(func(c *config.SAMLProvider) { c.IdPMetadataXML = agg; c.IdPEntityID = idp.EntityID }); err != nil {
		t.Errorf("aggregate with idp_entity_id: %v", err)
	}
	if err := mk(func(c *config.SAMLProvider) { c.IdPMetadataXML = "<not metadata" }); err == nil {
		t.Error("malformed metadata was accepted")
	}
	noKey := strings.Replace(md, `use="signing"`, `use="encryption"`, 1)
	if err := mk(func(c *config.SAMLProvider) { c.IdPMetadataXML = noKey }); err == nil || !strings.Contains(err.Error(), "signing") {
		t.Errorf("metadata without a signing certificate: %v", err)
	}
	if err := mk(func(c *config.SAMLProvider) { c.IdPMetadataFile = "/nonexistent/idp.xml" }); err == nil {
		t.Error("missing metadata file was accepted")
	}

	// A login works against file metadata, with no fetch at all.
	clock := clockwork.NewFakeClockAt(time.Now().UTC().Truncate(time.Second))
	idp2 := samltest.New(t, clock.Now)
	c := providerConfig(idp2, func(c *config.SAMLProvider) { c.IdPMetadataURL, c.IdPMetadataFile = "", "/etc/gw/idp.xml" })
	svc, err := saml.New([]config.SAMLProvider{c}, masterKey(), saml.Options{
		Replay: dptest.New(), Clock: dsig.NewFakeClock(clock),
		ReadFile: func(string) ([]byte, error) { return []byte(idp2.MetadataXML()), nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	r := &rig{t: t, idp: idp2, clock: clock, svc: svc, cfg: c}
	r.p, _ = svc.Provider("okta")
	if _, err := r.login(alice, samltest.Opts{}); err != nil {
		t.Fatalf("login with file metadata: %v", err)
	}
	if n := idp2.MetadataHits(); n != 0 {
		t.Errorf("file metadata was fetched %d times", n)
	}
}

func TestSPMetadata(t *testing.T) {
	r := newRig(t)
	r.idp.SetFailMetadata(true) // the SP metadata does not depend on the IdP
	b, err := r.p.SPMetadata()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(b, []byte(xml.Header)) {
		t.Error("no XML header")
	}
	var ed crewsaml.EntityDescriptor
	if err := xml.Unmarshal(b, &ed); err != nil {
		t.Fatalf("unmarshal: %v\n%s", err, b)
	}
	if ed.EntityID != console+"/api/v1/auth/saml/okta/metadata" || len(ed.SPSSODescriptors) != 1 {
		t.Fatalf("metadata = %s", b)
	}
	d := ed.SPSSODescriptors[0]
	if len(d.AssertionConsumerServices) != 2 {
		t.Fatalf("ACS = %+v", d.AssertionConsumerServices)
	}
	for i, want := range []string{console + acsPath, otherHost + acsPath} {
		a := d.AssertionConsumerServices[i]
		if a.Location != want || a.Binding != crewsaml.HTTPPostBinding || a.IsDefault == nil || *a.IsDefault != (i == 0) {
			t.Errorf("ACS[%d] = %+v", i, a)
		}
	}
	if len(d.SingleLogoutServices) != 0 || len(d.KeyDescriptors) != 0 || strings.Contains(string(b), "SingleLogoutService") || strings.Contains(string(b), "KeyDescriptor") {
		t.Errorf("metadata has SLO or keys: %s", b)
	}
	if d.WantAssertionsSigned == nil || !*d.WantAssertionsSigned || d.AuthnRequestsSigned == nil || *d.AuthnRequestsSigned {
		t.Errorf("WantAssertionsSigned = %v, AuthnRequestsSigned = %v", d.WantAssertionsSigned, d.AuthnRequestsSigned)
	}
	if len(d.NameIDFormats) != 1 || d.NameIDFormats[0] != crewsaml.PersistentNameIDFormat {
		t.Errorf("NameIDFormats = %v", d.NameIDFormats)
	}
	if strings.Contains(string(b), "HTTP-Artifact") {
		t.Error("HTTP-Artifact advertised")
	}

	r2 := newRig(t, func(c *config.SAMLProvider) { c.SPEntityID = "urn:example:gateway" })
	b, _ = r2.p.SPMetadata()
	if !strings.Contains(string(b), `entityID="urn:example:gateway"`) {
		t.Errorf("configured entity ID not used: %s", b)
	}
}
