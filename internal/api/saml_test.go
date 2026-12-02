package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Tuskira/tusk-ai-secured-gateway/internal/api/handlers"
	internalauth "github.com/Tuskira/tusk-ai-secured-gateway/internal/auth"
	oidcauth "github.com/Tuskira/tusk-ai-secured-gateway/internal/auth/oidc"
	"github.com/Tuskira/tusk-ai-secured-gateway/internal/auth/oidc/oidctest"
	"github.com/Tuskira/tusk-ai-secured-gateway/internal/auth/password"
	samlauth "github.com/Tuskira/tusk-ai-secured-gateway/internal/auth/saml"
	"github.com/Tuskira/tusk-ai-secured-gateway/internal/auth/saml/samltest"
	"github.com/Tuskira/tusk-ai-secured-gateway/internal/auth/session"
	"github.com/Tuskira/tusk-ai-secured-gateway/internal/config"
	"github.com/Tuskira/tusk-ai-secured-gateway/internal/dataplane/dptest"
	"github.com/Tuskira/tusk-ai-secured-gateway/internal/netguard/netguardtest"
	pkgauth "github.com/Tuskira/tusk-ai-secured-gateway/pkg/auth"
	"github.com/Tuskira/tusk-ai-secured-gateway/pkg/store"
)

const samlACS = "/api/v1/auth/saml/okta/acs"

// samlEnv is the real router, session Authenticator, CSRF middleware and
// rate limiter over an in-memory store, with SAML single sign-on against a
// local test IdP (internal/auth/saml/samltest) that signs real responses,
// next to an OIDC provider.
type samlEnv struct {
	t      *testing.T
	h      http.Handler
	st     *dptest.Store
	idp    *samltest.IdP
	tenant *store.Tenant
	lim    *internalauth.RateLimiter
}

func newSAMLEnv(t *testing.T, mutate ...func(*config.SAMLProvider)) *samlEnv {
	t.Helper()
	netguardtest.AllowLoopback()
	ctx := context.Background()
	st := dptest.New()
	e := &samlEnv{t: t, st: st, idp: samltest.New(t, nil)}
	e.tenant = &store.Tenant{ID: "3b9d1c2e-4f5a-4b6c-8d7e-9f0a1b2c3d4e", Slug: "acme", Name: "Acme"}
	if err := st.Tenants().Create(ctx, e.tenant); err != nil {
		t.Fatal(err)
	}
	pc := config.SAMLProvider{
		Name: "okta", DisplayName: "Okta", IdPMetadataURL: e.idp.MetadataURL(),
		ACSURL: ssoConsole + samlACS, NameAttribute: "displayName",
		Tenant: "acme", AllowedEmailDomains: []string{"example.com"},
	}
	for _, m := range mutate {
		m(&pc)
	}
	key := bytes.Repeat([]byte{7}, 32)
	svc, err := samlauth.New([]config.SAMLProvider{pc}, key, samlauth.Options{Replay: st})
	if err != nil {
		t.Fatal(err)
	}
	iss := oidctest.New(t)
	oidcSvc, err := oidcauth.New([]config.OIDCProvider{{
		Name: "corp", DisplayName: "Corp SSO", Issuer: iss.URL, ClientID: iss.ClientID, ClientSecretEnv: "X",
		RedirectURL: ssoConsole + "/api/v1/auth/oidc/corp/callback", Tenant: "acme", AllowedEmailDomains: []string{"example.com"},
	}}, key, oidcauth.Options{Getenv: func(string) string { return iss.ClientSecret }})
	if err != nil {
		t.Fatal(err)
	}
	e.lim = internalauth.NewRateLimiter(internalauth.RateLimiterConfig{Enabled: true, MaxFailures: 10, Window: time.Minute, Lockout: 5 * time.Minute})
	t.Cleanup(e.lim.Close)
	sess := session.New(st.Users(), st.UserSessions(), session.Options{})
	e.h = NewRouter(Deps{
		ServiceVersion: "test",
		Authenticator:  internalauth.RateLimitedAuthenticator(internalauth.Chain(&scriptedAuthenticator{}, sess), e.lim),
		Authorizer:     pkgauth.NewRoleAuthorizer(),
		Store:          st,
		RateLimiter:    e.lim,
		Console:        handlers.ConsoleConfig{CookieSecure: "auto", SessionMax: 24 * time.Hour},
		OIDC:           oidcSvc,
		SAML:           svc,
	})
	return e
}

// user creates a user of the env's tenant. By default the user is
// SSO-only (no usable password), which an email match links to under the
// default trust_email_attribute: false; withTempPassword gives it an
// admin-issued temporary password instead.
func (e *samlEnv) user(username, role string, edit ...func(*store.User)) *store.User {
	e.t.Helper()
	u := &store.User{TenantID: e.tenant.ID, Username: username, PasswordHash: password.Unusable, Role: role}
	for _, f := range edit {
		f(u)
	}
	if err := e.st.Users().Create(context.Background(), u); err != nil {
		e.t.Fatal(err)
	}
	return u
}

// withTempPassword gives a test user a usable, admin-issued temporary
// password.
func (e *samlEnv) withTempPassword(u *store.User) {
	u.PasswordHash, u.MustChangePassword = cHash(e.t, cpwAdmin), true
}

func trustEmail(p *config.SAMLProvider) { p.TrustEmailAttribute = true }

func (e *samlEnv) get(path string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, ssoConsole+path, nil)
	for _, c := range cookies {
		r.AddCookie(&http.Cookie{Name: c.Name, Value: c.Value})
	}
	w := httptest.NewRecorder()
	e.h.ServeHTTP(w, r)
	return w
}

func (e *samlEnv) postACS(path, body, contentType string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, ssoConsole+path, strings.NewReader(body))
	r.Header.Set("Content-Type", contentType)
	r.Header.Set("Origin", "https://idp.example.org") // cross-site, as from an IdP
	for _, c := range cookies {
		if c != nil {
			r.AddCookie(&http.Cookie{Name: c.Name, Value: c.Value})
		}
	}
	w := httptest.NewRecorder()
	e.h.ServeHTTP(w, r)
	return w
}

// start runs GET /start and returns the IdP redirect and the state cookie.
func (e *samlEnv) start(returnTo string) (string, *http.Cookie) {
	e.t.Helper()
	w := e.get("/api/v1/auth/saml/okta/start?return_to=" + url.QueryEscape(returnTo))
	if w.Code != http.StatusFound {
		e.t.Fatalf("start = %d %s", w.Code, w.Body)
	}
	c := cookieNamed(w, samlauth.StateCookieSecure)
	if c == nil {
		e.t.Fatalf("start set no %s cookie", samlauth.StateCookieSecure)
	}
	return w.Header().Get("Location"), c
}

// login drives start -> IdP -> ACS and returns the ACS answer.
func (e *samlEnv) login(u samltest.User, returnTo string, o ...samltest.Opts) *httptest.ResponseRecorder {
	e.t.Helper()
	loc, c := e.start(returnTo)
	var opts samltest.Opts
	if len(o) > 0 {
		opts = o[0]
	}
	resp, relay := e.idp.Respond(e.t, loc, u, opts)
	form := url.Values{"SAMLResponse": {resp}, "RelayState": {relay}}
	return e.postACS(samlACS, form.Encode(), "application/x-www-form-urlencoded", c)
}

func samlUser(sub, email string) samltest.User {
	return samltest.User{NameID: sub, Emails: []string{email}}
}

func (e *samlEnv) audit(action string) []*store.AuthAuditEntry {
	rows, _, err := e.st.AuthAudit().List(context.Background(), e.tenant.ID, store.AuthAuditListOptions{Action: action})
	if err != nil {
		e.t.Fatal(err)
	}
	return rows
}

func wantSSOError(t *testing.T, w *httptest.ResponseRecorder, code string) {
	t.Helper()
	if w.Code != http.StatusFound || w.Header().Get("Location") != "/login?sso_error="+code {
		t.Fatalf("ACS = %d Location %q, want 302 to /login?sso_error=%s", w.Code, w.Header().Get("Location"), code)
	}
	if c := cookieNamed(w, session.CookieName); c != nil && c.MaxAge >= 0 {
		t.Errorf("a refused login set a session cookie: %+v", c)
	}
}

func TestSAMLAuthConfigListsBothProtocols(t *testing.T) {
	e := newSAMLEnv(t)
	w := e.get("/api/v1/auth/config")
	var got struct {
		SSO []map[string]string `json:"sso_providers"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	want := []map[string]string{
		{"name": "corp", "display_name": "Corp SSO", "start_url": "/api/v1/auth/oidc/corp/start", "protocol": "oidc"},
		{"name": "okta", "display_name": "Okta", "start_url": "/api/v1/auth/saml/okta/start", "protocol": "saml"},
	}
	if len(got.SSO) != 2 {
		t.Fatalf("sso_providers = %v", got.SSO)
	}
	for i := range want {
		for k, v := range want[i] {
			if got.SSO[i][k] != v {
				t.Errorf("sso_providers[%d][%s] = %q, want %q", i, k, got.SSO[i][k], v)
			}
		}
	}
}

func TestSAMLLoginStartsAUserSession(t *testing.T) {
	e := newSAMLEnv(t, trustEmail)
	u := e.user("alice@example.com", store.UserRoleViewer, e.withTempPassword)

	w := e.login(samlUser("00u-alice", "Alice@Example.com"), "/connectors?tab=1")
	if w.Code != http.StatusOK {
		t.Fatalf("ACS = %d %s (Location %s)", w.Code, w.Body, w.Header().Get("Location"))
	}
	if !strings.Contains(w.Body.String(), `content="0;url=/connectors?tab=1"`) || !strings.Contains(w.Header().Get("Content-Security-Policy"), "default-src 'none'") {
		t.Errorf("completion page = %s / CSP %q", w.Body, w.Header().Get("Content-Security-Policy"))
	}
	gw := cookieNamed(w, session.CookieName)
	if gw == nil || gw.Value == "" || !gw.HttpOnly || gw.SameSite != http.SameSiteStrictMode || !gw.Secure {
		t.Fatalf("session cookie = %+v", gw)
	}
	for _, name := range []string{samlauth.StateCookieSecure, samlauth.StateCookiePlain} {
		if c := cookieNamed(w, name); c == nil || c.MaxAge >= 0 {
			t.Errorf("login-state cookie %s not cleared: %+v", name, c)
		}
	}

	me := e.get("/api/v1/auth/me", gw)
	var view struct {
		Kind               string `json:"kind"`
		AuthMethod         string `json:"auth_method"`
		CSRFToken          string `json:"csrf_token"`
		MustChangePassword bool   `json:"must_change_password"`
		User               struct {
			ID string `json:"id"`
		} `json:"user"`
	}
	if err := json.Unmarshal(me.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if me.Code != http.StatusOK || view.Kind != "user" || view.AuthMethod != pkgauth.AuthMethodSAML || view.User.ID != u.ID || view.CSRFToken == "" {
		t.Fatalf("/auth/me = %d %s", me.Code, me.Body)
	}
	if view.MustChangePassword {
		t.Error("must_change_password = true on a SAML session")
	}
	sess, err := e.st.UserSessions().Get(context.Background(), session.HashToken(gw.Value))
	if err != nil || sess.AuthMethod != store.SessionAuthSAML {
		t.Errorf("session = %+v, %v; want auth_method saml", sess, err)
	}

	// CSRF applies to a SAML session like any other.
	r := httptest.NewRequest(http.MethodPost, ssoConsole+"/api/v1/auth/logout", nil)
	r.AddCookie(&http.Cookie{Name: gw.Name, Value: gw.Value})
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, r)
	if rec.Code != http.StatusForbidden {
		t.Errorf("logout without CSRF = %d, want 403", rec.Code)
	}

	if ok := e.audit("login_ok"); len(ok) != 1 || ok[0].Detail != "saml:okta" || ok[0].TargetUserID != u.ID {
		t.Errorf("login_ok audit = %+v", ok)
	}
	link, err := e.st.UserIdentities().GetBySubject(context.Background(), e.tenant.ID, "okta", e.idp.EntityID, "00u-alice")
	if err != nil || link.UserID != u.ID || link.Email != "alice@example.com" {
		t.Errorf("identity link = %+v, %v", link, err)
	}
	// The temporary password the admin issued is discarded on first link.
	got, _ := e.st.Users().Get(context.Background(), e.tenant.ID, u.ID)
	if !password.IsUnusable(got.PasswordHash) || got.MustChangePassword {
		t.Errorf("temporary password kept: %+v", got)
	}
	if pr := e.audit("password_reset"); len(pr) != 1 || pr[0].Detail != "saml:okta: unused temporary password discarded" {
		t.Errorf("password_reset audit = %+v", pr)
	}

	// A later login matches by subject even when the address changed.
	w = e.login(samlUser("00u-alice", "alice.renamed@example.com"), "/")
	if w.Code != http.StatusOK {
		t.Fatalf("second login = %d %s", w.Code, w.Header().Get("Location"))
	}
}

func TestSAMLRefusals(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*config.SAMLProvider)
		setup  func(e *samlEnv)
		user   samltest.User
		opts   samltest.Opts
		code   string
	}{
		{name: "unknown user", user: samlUser("s", "nobody@example.com"), code: "no_user"},
		{name: "disallowed domain", setup: func(e *samlEnv) { e.user("eve@evil.example.net", "viewer") },
			user: samlUser("s", "eve@evil.example.net"), code: "domain"},
		{name: "disabled user", setup: func(e *samlEnv) { e.user("dan@example.com", "viewer", func(u *store.User) { u.Disabled = true }) },
			user: samlUser("s", "dan@example.com"), code: "disabled"},
		{name: "platform-admin", setup: func(e *samlEnv) { e.user("root@example.com", store.UserRolePlatformAdmin) },
			user: samlUser("s", "root@example.com"), code: "role"},
		{name: "already linked to another subject", setup: func(e *samlEnv) {
			e.user("carol@example.com", "viewer")
			if w := e.login(samlUser("sub-carol", "carol@example.com"), "/"); w.Code != http.StatusOK {
				e.t.Fatalf("setup login = %d", w.Code)
			}
		}, user: samlUser("sub-intruder", "carol@example.com"), code: "linked"},
		{name: "bad signature", setup: func(e *samlEnv) { e.user("alice@example.com", "viewer") },
			user: samlUser("s", "alice@example.com"), opts: samltest.Opts{NoAssertionSignature: true}, code: "token"},
		{name: "IdP refused", user: samlUser("s", "alice@example.com"),
			opts: samltest.Opts{SignResponse: true, Status: "urn:oasis:names:tc:SAML:2.0:status:Requester"}, code: "provider"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var muts []func(*config.SAMLProvider)
			if tc.mutate != nil {
				muts = append(muts, tc.mutate)
			}
			e := newSAMLEnv(t, muts...)
			if tc.setup != nil {
				tc.setup(e)
			}
			w := e.login(tc.user, "/", tc.opts)
			wantSSOError(t, w, tc.code)
			fails := e.audit("login_fail")
			if len(fails) == 0 || fails[0].Detail != "saml:okta:"+tc.code {
				t.Errorf("login_fail audit = %+v, want detail saml:okta:%s", fails, tc.code)
			}
		})
	}
}

// Without trust_email_attribute the email attribute is treated like an
// unverified OIDC email: a first login links by email only to a user with
// no usable password. A user with a password (here an admin) is refused
// (link_required), so an IdP account that sets its own email attribute
// cannot take that user over; with the flag set the same login links.
func TestSAMLLinkToPasswordUserNeedsTrustedEmail(t *testing.T) {
	e := newSAMLEnv(t)
	admin := e.user("admin@example.com", store.UserRoleAdmin, e.withTempPassword)
	wantSSOError(t, e.login(samlUser("00u-attacker", "admin@example.com"), "/"), "link_required")
	if fails := e.audit("login_fail"); len(fails) != 1 || fails[0].Detail != "saml:okta:link_required" || fails[0].TargetUserID != admin.ID {
		t.Errorf("login_fail audit = %+v", fails)
	}
	if _, err := e.st.UserIdentities().GetBySubject(context.Background(), e.tenant.ID, "okta", e.idp.EntityID, "00u-attacker"); err == nil {
		t.Error("a refused login created an identity link")
	}
	got, _ := e.st.Users().Get(context.Background(), e.tenant.ID, admin.ID)
	if password.IsUnusable(got.PasswordHash) {
		t.Error("a refused login discarded the user's password")
	}

	// An SSO-only user links without the flag.
	e.user("sso@example.com", store.UserRoleViewer)
	if w := e.login(samlUser("00u-sso", "sso@example.com"), "/"); w.Code != http.StatusOK {
		t.Fatalf("SSO-only user: ACS = %d %s", w.Code, w.Header().Get("Location"))
	}

	// With trust_email_attribute the password user links.
	e2 := newSAMLEnv(t, trustEmail)
	e2.user("admin@example.com", store.UserRoleAdmin, e2.withTempPassword)
	if w := e2.login(samlUser("00u-admin", "admin@example.com"), "/"); w.Code != http.StatusOK {
		t.Fatalf("trusted email: ACS = %d %s", w.Code, w.Header().Get("Location"))
	}
}

func TestSAMLPlatformAdminAllowedWhenConfigured(t *testing.T) {
	e := newSAMLEnv(t, func(p *config.SAMLProvider) { p.AllowPlatformAdmin = true })
	e.user("root@example.com", store.UserRolePlatformAdmin)
	if w := e.login(samlUser("s", "root@example.com"), "/"); w.Code != http.StatusOK {
		t.Fatalf("ACS = %d %s", w.Code, w.Header().Get("Location"))
	}
}

func TestSAMLJustInTimeProvisioning(t *testing.T) {
	e := newSAMLEnv(t, func(p *config.SAMLProvider) { p.Provision = config.OIDCProvisionJIT })
	u := samlUser("00u-nina", "nina@example.com")
	u.Attributes = map[string][]string{"displayName": {"Nina New"}}
	if w := e.login(u, "/"); w.Code != http.StatusOK {
		t.Fatalf("ACS = %d %s", w.Code, w.Header().Get("Location"))
	}
	got, err := e.st.Users().GetByUsername(context.Background(), e.tenant.ID, "nina@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if got.Role != store.UserRoleViewer || !password.IsUnusable(got.PasswordHash) || got.DisplayName != "Nina New" {
		t.Errorf("provisioned user = %+v", got)
	}
	if rows := e.audit("user_create"); len(rows) != 1 || rows[0].Detail != "role=viewer saml:okta" {
		t.Errorf("user_create audit = %+v", rows)
	}
}

func TestSAMLProviderSessionMax(t *testing.T) {
	e := newSAMLEnv(t, func(p *config.SAMLProvider) { p.SessionMax = time.Hour })
	e.user("alice@example.com", "viewer")
	gw := cookieNamed(e.login(samlUser("s", "alice@example.com"), "/"), session.CookieName)
	if gw == nil || gw.MaxAge != 3600 {
		t.Fatalf("session cookie = %+v, want MaxAge 3600", gw)
	}
}

func TestSAMLReplayIsRefused(t *testing.T) {
	e := newSAMLEnv(t)
	e.user("alice@example.com", "viewer")
	loc, c := e.start("/")
	resp, relay := e.idp.Respond(t, loc, samlUser("s", "alice@example.com"), samltest.Opts{})
	body := url.Values{"SAMLResponse": {resp}, "RelayState": {relay}}.Encode()
	if w := e.postACS(samlACS, body, "application/x-www-form-urlencoded", c); w.Code != http.StatusOK {
		t.Fatalf("first use = %d %s", w.Code, w.Header().Get("Location"))
	}
	// The same response and the captured state cookie, again.
	wantSSOError(t, e.postACS(samlACS, body, "application/x-www-form-urlencoded", c), "token")
	if fails := e.audit("login_fail"); len(fails) != 1 || fails[0].Detail != "saml:okta:token" {
		t.Errorf("login_fail audit = %+v", fails)
	}
}

// Failures before the login state verifies (anyone can make a visitor's
// browser post to the ACS) and IdP-side failures never lock the visitor's
// IP out; refused real logins do.
func TestSAMLLockoutRules(t *testing.T) {
	e := newSAMLEnv(t)
	form := "application/x-www-form-urlencoded"
	for i := 0; i < 25; i++ {
		wantSSOError(t, e.postACS(samlACS, "SAMLResponse=x&RelayState=y", form), "state")
		wantSSOError(t, e.postACS("/api/v1/auth/saml/nope/acs", "SAMLResponse=x", form), "provider")
		wantSSOError(t, e.postACS(samlACS, `{"a":1}`, "application/json"), "state")
	}
	for i := 0; i < 12; i++ {
		wantSSOError(t, e.login(samlUser("s", "x@example.com"), "/", samltest.Opts{SignResponse: true, Status: "urn:oasis:names:tc:SAML:2.0:status:Responder"}), "provider")
	}
	if w := e.get("/api/v1/auth/config"); w.Code != http.StatusOK {
		t.Fatalf("/auth/config after forged ACS posts = %d, want 200 (not locked out)", w.Code)
	}
	if len(e.audit("login_fail")) == 0 {
		t.Error("forged ACS posts are not audited")
	}
	for i := 0; i < 10; i++ {
		wantSSOError(t, e.login(samlUser("s", "x@example.com"), "/", samltest.Opts{NoAssertionSignature: true}), "token")
	}
	if w := e.get("/api/v1/auth/config"); w.Code != http.StatusTooManyRequests {
		t.Errorf("/auth/config after 10 refused real logins = %d, want 429", w.Code)
	}
}

// stateCleared reports whether the answer deletes a login-state cookie.
func stateCleared(w *httptest.ResponseRecorder) bool {
	for _, name := range []string{samlauth.StateCookieSecure, samlauth.StateCookiePlain} {
		if c := cookieNamed(w, name); c != nil && c.MaxAge < 0 {
			return true
		}
	}
	return false
}

// Any page can make the browser POST to the ACS cross-site, and the
// secure state cookie is SameSite=None: a blind POST must not delete the
// login state of a login in flight. Only an answer that opened this
// browser's state and matched its RelayState clears it.
func TestSAMLBlindACSPostKeepsLoginState(t *testing.T) {
	e := newSAMLEnv(t)
	e.user("alice@example.com", "viewer")
	loc, c := e.start("/")
	form := "application/x-www-form-urlencoded"
	for name, w := range map[string]*httptest.ResponseRecorder{
		"no form":               e.postACS(samlACS, "", form, c),
		"no SAMLResponse":       e.postACS(samlACS, "RelayState=x", form, c),
		"wrong content type":    e.postACS(samlACS, `{"a":1}`, "application/json", c),
		"mismatched RelayState": e.postACS(samlACS, url.Values{"SAMLResponse": {"x"}, "RelayState": {"guess"}}.Encode(), form, c),
		"no cookie":             e.postACS(samlACS, "SAMLResponse=x&RelayState=y", form),
	} {
		wantSSOError(t, w, "state")
		if stateCleared(w) {
			t.Errorf("%s: the answer deletes the login-state cookie", name)
		}
	}
	// The real response still completes the login.
	resp, relay := e.idp.Respond(t, loc, samlUser("00u-alice", "alice@example.com"), samltest.Opts{})
	w := e.postACS(samlACS, url.Values{"SAMLResponse": {resp}, "RelayState": {relay}}.Encode(), form, c)
	if w.Code != http.StatusOK || !stateCleared(w) {
		t.Fatalf("real response = %d (Location %q), state cleared %v", w.Code, w.Header().Get("Location"), stateCleared(w))
	}

	// A refusal after the state matched (a bad signature) clears it.
	w = e.login(samlUser("00u-alice", "alice@example.com"), "/", samltest.Opts{NoAssertionSignature: true})
	wantSSOError(t, w, "token")
	if !stateCleared(w) {
		t.Error("a refusal after the state matched kept the login-state cookie")
	}
}

func TestSAMLBodyLimitAndUnknownProvider(t *testing.T) {
	e := newSAMLEnv(t)
	_, c := e.start("/")
	big := "RelayState=x&SAMLResponse=" + strings.Repeat("A", 300<<10)
	wantSSOError(t, e.postACS(samlACS, big, "application/x-www-form-urlencoded", c), "state")

	if w := e.get("/api/v1/auth/saml/nope/metadata"); w.Code != http.StatusNotFound {
		t.Errorf("metadata of an unknown provider = %d, want 404", w.Code)
	}
	if w := e.get("/api/v1/auth/saml/nope/start"); w.Code != http.StatusFound || w.Header().Get("Location") != "/login?sso_error=provider" {
		t.Errorf("start of an unknown provider = %d %q", w.Code, w.Header().Get("Location"))
	}
}

func TestSAMLStartAndMetadataRoutes(t *testing.T) {
	e := newSAMLEnv(t)
	w := e.get("/api/v1/auth/saml/okta/start?return_to=" + url.QueryEscape("//evil.example.net"))
	if w.Code != http.StatusFound || !strings.HasPrefix(w.Header().Get("Location"), e.idp.SSOURL+"?SAMLRequest=") || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("start = %d %q", w.Code, w.Header().Get("Location"))
	}
	c := cookieNamed(w, samlauth.StateCookieSecure)
	if c == nil || !c.Secure || !c.HttpOnly || c.SameSite != http.SameSiteNoneMode || c.Path != "/" {
		t.Errorf("state cookie = %+v", c)
	}
	m := e.get("/api/v1/auth/saml/okta/metadata")
	if m.Code != http.StatusOK || m.Header().Get("Content-Type") != "application/samlmetadata+xml" ||
		!strings.Contains(m.Body.String(), `Location="`+ssoConsole+samlACS+`"`) {
		t.Errorf("metadata = %d %s %s", m.Code, m.Header().Get("Content-Type"), m.Body)
	}
	// The off-site return_to was replaced by "/".
	loc := w.Header().Get("Location")
	resp, relay := e.idp.Respond(t, loc, samlUser("s", "alice@example.com"), samltest.Opts{})
	e.user("alice@example.com", "viewer")
	done := e.postACS(samlACS, url.Values{"SAMLResponse": {resp}, "RelayState": {relay}}.Encode(), "application/x-www-form-urlencoded", c)
	if !strings.Contains(done.Body.String(), `content="0;url=/"`) {
		t.Errorf("an off-site return_to was kept: %s", done.Body)
	}
}

func TestSAMLRoutesWithoutProviders(t *testing.T) {
	h := NewRouter(Deps{ServiceVersion: "test", Authenticator: &scriptedAuthenticator{}, Authorizer: pkgauth.NewRoleAuthorizer(), Store: dptest.New()})
	r := httptest.NewRequest(http.MethodGet, ssoConsole+"/api/v1/auth/config", nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if !strings.Contains(w.Body.String(), `"sso_providers":[]`) {
		t.Errorf("/auth/config without SSO = %s", w.Body)
	}
	r = httptest.NewRequest(http.MethodGet, ssoConsole+"/api/v1/auth/saml/okta/metadata", nil)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusNotFound {
		t.Errorf("metadata without SAML = %d", w.Code)
	}
}
