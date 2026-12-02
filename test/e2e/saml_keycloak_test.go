//go:build e2e

package e2e

// SAML single sign-on end to end: two real gateways (gateway.Run, one real
// Postgres) against a REAL Keycloak, driven like a browser (an HTTP client
// with a cookie jar that fills in Keycloak's HTML login form and submits
// its auto-post form). Nothing is faked: the IdP metadata, the signed
// Response, the login form and the HTTP-POST binding are Keycloak's own.
//
// Run it with the same Keycloak and environment as oidc_keycloak_test.go:
//
//	docker run -d --rm --name gw-oidc-keycloak -p 127.0.0.1:18180:8080 \
//	  -e KC_BOOTSTRAP_ADMIN_USERNAME=admin -e KC_BOOTSTRAP_ADMIN_PASSWORD=admin \
//	  quay.io/keycloak/keycloak:26.3.3 start-dev
//
//	GATEWAY_TEST_DATABASE_URL=postgres://... \
//	GATEWAY_MASTER_KEY=$(go run ./cmd/gateway secrets genkey) \
//	GATEWAY_TEST_KEYCLOAK_URL=http://localhost:18180 \
//	GATEWAY_TEST_KEYCLOAK_ADMIN=admin GATEWAY_TEST_KEYCLOAK_ADMIN_PASSWORD=admin \
//	go test -tags e2e ./test/e2e/ -run TestSAMLKeycloak -v
//
// The second gateway (replica B) shares the database and master key, and
// proves one-time assertion use across replicas: a response replica A
// accepted is refused by B, even with the captured login-state cookie.

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Tuskira/tusk-ai-secured-gateway/internal/auth/password"
	"github.com/Tuskira/tusk-ai-secured-gateway/internal/store/postgres"
	"github.com/Tuskira/tusk-ai-secured-gateway/pkg/gateway"
	"github.com/Tuskira/tusk-ai-secured-gateway/pkg/store"
)

// samlClient creates a SAML client in the realm for one gateway provider:
// clientId = the SP entity ID, the only ACS URL acs, unsigned
// AuthnRequests, signed responses and assertions (RSA-SHA256), persistent
// NameIDs, and the user's email released as the "email" attribute.
func (k *keycloak) samlClient(entityID, acs string) {
	k.t.Helper()
	k.admin(http.MethodPost, "/"+k.realm+"/clients", map[string]any{
		"clientId": entityID, "enabled": true, "protocol": "saml",
		"redirectUris": []string{acs}, "frontchannelLogout": false,
		"attributes": map[string]string{
			"saml_assertion_consumer_url_post": acs,
			"saml.client.signature":            "false",
			"saml.server.signature":            "true",
			"saml.assertion.signature":         "true",
			"saml.signature.algorithm":         "RSA_SHA256",
			"saml_name_id_format":              "persistent",
			"saml.force.name.id.format":        "true",
			"saml.authnstatement":              "true",
		},
		"protocolMappers": []map[string]any{{
			"name": "email", "protocol": "saml", "protocolMapper": "saml-user-property-mapper",
			"config": map[string]string{"user.attribute": "email", "attribute.name": "email", "attribute.nameformat": "Basic"},
		}},
	})
}

// samlSetup creates the realm and returns its IdP metadata URL.
func (k *keycloak) samlSetup() string {
	k.t.Helper()
	k.realm = "gw-saml-" + strings.ReplaceAll(fmt.Sprint(time.Now().UnixNano()), "-", "")
	k.admin(http.MethodPost, "", map[string]any{"realm": k.realm, "enabled": true, "sslRequired": "none"})
	k.t.Cleanup(func() { k.admin(http.MethodDelete, "/"+k.realm, nil) })
	return k.base + "/realms/" + k.realm + "/protocol/saml/descriptor"
}

var (
	reSAMLForm     = regexp.MustCompile(`(?s)<form[^>]*action="([^"]+)"`)
	reSAMLResponse = regexp.MustCompile(`name="SAMLResponse"\s+value="([^"]+)"`)
	reRelayState   = regexp.MustCompile(`name="RelayState"\s+value="([^"]+)"`)
)

// samlPost is what Keycloak's auto-post page would submit to the ACS.
type samlPost struct {
	action       string
	samlResponse string
	relayState   string
	stateCookie  *http.Cookie
}

// toACS starts a SAML login at the gateway, signs in at Keycloak as
// username, and returns the form Keycloak's auto-post page would submit,
// plus the login-state cookie the start set, without submitting it.
func (b *browser) toACS(gw, provider, username string) samlPost {
	b.t.Helper()
	startURL := gw + "/api/v1/auth/saml/" + provider + "/start?return_to=%2Fconnectors"
	resp, body := b.get(startURL)
	m := reLoginForm.FindStringSubmatch(body)
	if resp.StatusCode != http.StatusOK || m == nil || resp.Request.URL.Host == b.gwHost {
		b.t.Fatalf("start -> keycloak login page: HTTP %d at %s, no kc-form-login form %.300s", resp.StatusCode, resp.Request.URL, body)
	}
	u, _ := url.Parse(startURL)
	var state *http.Cookie
	for _, c := range b.c.Jar.Cookies(u) {
		if c.Name == "gw_saml" {
			state = c
		}
	}
	if state == nil {
		b.t.Fatal("start set no gw_saml cookie (plain-http loopback ACS)")
	}
	req, _ := http.NewRequest(http.MethodPost, html.UnescapeString(m[1]),
		strings.NewReader(url.Values{"username": {username}, "password": {kcUserPassword}, "credentialId": {""}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, body = b.do(req)
	fm, sm, rm := reSAMLForm.FindStringSubmatch(body), reSAMLResponse.FindStringSubmatch(body), reRelayState.FindStringSubmatch(body)
	if resp.StatusCode != http.StatusOK || fm == nil || sm == nil || rm == nil {
		b.t.Fatalf("keycloak login POST: HTTP %d, no SAML auto-post form: %.500s", resp.StatusCode, body)
	}
	return samlPost{action: html.UnescapeString(fm[1]), samlResponse: html.UnescapeString(sm[1]),
		relayState: html.UnescapeString(rm[1]), stateCookie: state}
}

// submit posts p to the ACS from this browser (its cookie jar).
func (b *browser) submit(p samlPost) (*http.Response, string) {
	b.t.Helper()
	req, _ := http.NewRequest(http.MethodPost, p.action,
		strings.NewReader(url.Values{"SAMLResponse": {p.samlResponse}, "RelayState": {p.relayState}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return b.do(req)
}

// startReplica runs one more gateway.Run over the same database with its
// own listeners, and waits for its API plane.
func startReplica(t *testing.T) string {
	t.Helper()
	api := freeRunAddr(t)
	for k, v := range map[string]string{
		"GATEWAY_MCP_ADDRESS": freeRunAddr(t), "GATEWAY_API_ADDRESS": api,
		"GATEWAY_LLM_PROXY_ADDRESS": freeRunAddr(t), "GATEWAY_METRICS_DRIVER": "none",
	} {
		t.Setenv(k, v)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- gateway.Run(ctx, gateway.Options{Version: "saml-e2e-b"}) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(20 * time.Second):
			t.Error("replica B did not stop within 20s")
		}
	})
	deadline := time.Now().Add(20 * time.Second)
	for {
		select {
		case err := <-done:
			t.Fatalf("replica B: gateway.Run returned during startup: %v", err)
		default:
		}
		resp, err := http.Get("http://" + api + "/api/v1/health")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return api
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("replica B never became healthy: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestSAMLKeycloakEndToEnd(t *testing.T) {
	kc := newKeycloak(t)
	a := setupRunEnv(t)

	gw := "http://" + a.api
	mdURL := kc.samlSetup()
	providers := map[string]string{"keycloak": "existing", "kc-jit": "jit"}
	var cfg []map[string]any
	for _, name := range []string{"keycloak", "kc-jit"} {
		acs := gw + "/api/v1/auth/saml/" + name + "/acs"
		kc.samlClient(gw+"/api/v1/auth/saml/"+name+"/metadata", acs)
		cfg = append(cfg, map[string]any{
			"name": name, "display_name": "Keycloak SAML " + name, "idp_metadata_url": mdURL,
			"acs_url": acs, "tenant": "saml-e2e", "allowed_email_domains": []string{"example.com"},
			"provision": providers[name],
			// alice has a password: only a provider that trusts the email
			// attribute may link her by email (kc-jit refuses bob below).
			"trust_email_attribute": name == "keycloak",
		})
	}
	for _, u := range [][2]string{
		{"alice", "alice@example.com"}, {"nobody", "nobody@example.com"},
		{"nina", "nina@example.com"}, {"eve", "eve@evil.example.net"}, {"bob", "bob@example.com"},
	} {
		kc.user(u[0], u[1])
	}
	raw, _ := json.Marshal(cfg)
	t.Setenv("GATEWAY_AUTH_SAML_PROVIDERS", string(raw))
	// The IdP is on this machine: open the egress guard for loopback.
	t.Setenv("GATEWAY_EGRESS_ALLOWED_CIDRS", "127.0.0.0/8,::1/128")
	startRun(t, a, gateway.Options{Version: "saml-e2e-a"})
	replicaB := startReplica(t)

	ctx := context.Background()
	dsn := fmt.Sprintf("postgres://%s:%s@%s:%s/%s?sslmode=%s",
		os.Getenv("GATEWAY_DATABASE_USER"), url.QueryEscape(os.Getenv("GATEWAY_DATABASE_PASSWORD")),
		os.Getenv("GATEWAY_DATABASE_HOST"), os.Getenv("GATEWAY_DATABASE_PORT"),
		os.Getenv("GATEWAY_DATABASE_DATABASE"), os.Getenv("GATEWAY_DATABASE_SSL_MODE"))
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	st := postgres.New(db)
	tenant := &store.Tenant{Slug: "saml-e2e", Name: "SAML e2e"}
	if err := st.Tenants().Create(ctx, tenant); err != nil {
		t.Fatal(err)
	}
	hash, err := password.Hash("a-temporary-password-1")
	if err != nil {
		t.Fatal(err)
	}
	alice := &store.User{TenantID: tenant.ID, Username: "alice@example.com", PasswordHash: hash, Role: store.UserRoleAdmin, MustChangePassword: true}
	if err := st.Users().Create(ctx, alice); err != nil {
		t.Fatal(err)
	}
	bob := &store.User{TenantID: tenant.ID, Username: "bob@example.com", PasswordHash: hash, Role: store.UserRoleAdmin}
	if err := st.Users().Create(ctx, bob); err != nil {
		t.Fatal(err)
	}
	lastAudit := func(action string) string {
		t.Helper()
		var detail string
		if err := db.QueryRowContext(ctx, `SELECT detail FROM auth_audit WHERE tenant_id = $1 AND action = $2 ORDER BY id DESC LIMIT 1`,
			tenant.ID, action).Scan(&detail); err != nil {
			t.Fatalf("read %s audit: %v", action, err)
		}
		return detail
	}
	gwHost := a.api

	t.Run("auth config lists the providers", func(t *testing.T) {
		resp, body := newBrowser(t, gwHost).get(gw + "/api/v1/auth/config")
		if resp.StatusCode != http.StatusOK || !strings.Contains(body, `"start_url":"/api/v1/auth/saml/keycloak/start","protocol":"saml"`) {
			t.Fatalf("auth/config: %d %s", resp.StatusCode, body)
		}
	})

	t.Run("sp metadata", func(t *testing.T) {
		resp, body := newBrowser(t, gwHost).get(gw + "/api/v1/auth/saml/keycloak/metadata")
		if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "application/samlmetadata+xml" ||
			!strings.Contains(body, `Location="`+gw+`/api/v1/auth/saml/keycloak/acs"`) {
			t.Fatalf("metadata: %d %s", resp.StatusCode, body)
		}
	})

	var accepted samlPost
	t.Run("login on replica A", func(t *testing.T) {
		b := newBrowser(t, gwHost)
		p := b.toACS(gw, "keycloak", "alice")
		if p.action != gw+"/api/v1/auth/saml/keycloak/acs" {
			t.Fatalf("Keycloak posts to %s", p.action)
		}
		resp, body := b.submit(p)
		if resp.StatusCode != http.StatusOK || !strings.Contains(body, `content="0;url=/connectors"`) {
			t.Fatalf("ACS: HTTP %d %s (Location %q)", resp.StatusCode, body, resp.Header.Get("Location"))
		}
		accepted = p
		resp, body = b.get(gw + "/api/v1/auth/me")
		var me struct {
			AuthMethod string              `json:"auth_method"`
			MustChange bool                `json:"must_change_password"`
			User       struct{ ID string } `json:"user"`
		}
		if err := json.Unmarshal([]byte(body), &me); err != nil || resp.StatusCode != http.StatusOK ||
			me.AuthMethod != "saml" || me.User.ID != alice.ID || me.MustChange {
			t.Fatalf("/auth/me: %d %s", resp.StatusCode, body)
		}
		if d := lastAudit("login_ok"); d != "saml:keycloak" {
			t.Errorf("login_ok detail = %q", d)
		}
		var subject, issuer string
		if err := db.QueryRowContext(ctx, `SELECT subject, issuer FROM user_identities WHERE tenant_id = $1 AND provider = 'keycloak' AND user_id = $2`,
			tenant.ID, alice.ID).Scan(&subject, &issuer); err != nil || subject == "" || issuer != kc.base+"/realms/"+kc.realm {
			t.Errorf("identity link: subject %q issuer %q, %v", subject, issuer, err)
		}
		var n int
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM sso_assertion_uses WHERE tenant_id = $1 AND provider = 'keycloak'`, tenant.ID).Scan(&n); err != nil || n != 1 {
			t.Errorf("sso_assertion_uses rows = %d, %v; want 1", n, err)
		}
	})

	t.Run("replay on replica B is refused", func(t *testing.T) {
		if accepted.samlResponse == "" {
			t.Skip("no accepted response to replay")
		}
		// The same SAMLResponse and RelayState, with the captured state
		// cookie, sent to replica B's listener. Host names replica A (the
		// ACS URL Keycloak signed into Destination and Recipient), so every
		// other check passes and only one-time use can refuse it.
		req, _ := http.NewRequest(http.MethodPost, "http://"+replicaB+"/api/v1/auth/saml/keycloak/acs",
			strings.NewReader(url.Values{"SAMLResponse": {accepted.samlResponse}, "RelayState": {accepted.relayState}}.Encode()))
		req.Host = gwHost
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.AddCookie(&http.Cookie{Name: accepted.stateCookie.Name, Value: accepted.stateCookie.Value})
		resp, err := (&http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != "/login?sso_error=token" {
			t.Fatalf("replay on B: %d Location %q, want 302 to /login?sso_error=token", resp.StatusCode, resp.Header.Get("Location"))
		}
		for _, c := range resp.Cookies() {
			if c.Name == "gw_session" && c.MaxAge >= 0 {
				t.Errorf("replay set a session cookie")
			}
		}
		if d := lastAudit("login_fail"); d != "saml:keycloak:token" {
			t.Errorf("login_fail detail = %q, want saml:keycloak:token", d)
		}
	})

	t.Run("just-in-time user", func(t *testing.T) {
		b := newBrowser(t, gwHost)
		resp, body := b.submit(b.toACS(gw, "kc-jit", "nina"))
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("ACS: HTTP %d %s (Location %q)", resp.StatusCode, body, resp.Header.Get("Location"))
		}
		u, err := st.Users().GetByUsername(ctx, tenant.ID, "nina@example.com")
		if err != nil || u.Role != store.UserRoleViewer || !password.IsUnusable(u.PasswordHash) {
			t.Fatalf("JIT user = %+v, %v", u, err)
		}
		if d := lastAudit("user_create"); d != "role=viewer saml:kc-jit" {
			t.Errorf("user_create detail = %q", d)
		}
	})

	for _, tc := range []struct{ name, provider, user, code string }{
		{"unknown user (provision existing)", "keycloak", "nobody", "no_user"},
		{"disallowed domain", "kc-jit", "eve", "domain"},
		{"password user, untrusted email attribute", "kc-jit", "bob", "link_required"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newBrowser(t, gwHost)
			resp, _ := b.submit(b.toACS(gw, tc.provider, tc.user))
			if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != "/login?sso_error="+tc.code {
				t.Fatalf("ACS: %d Location %q, want sso_error=%s", resp.StatusCode, resp.Header.Get("Location"), tc.code)
			}
			if d := lastAudit("login_fail"); d != "saml:"+tc.provider+":"+tc.code {
				t.Errorf("login_fail detail = %q", d)
			}
		})
	}
}
