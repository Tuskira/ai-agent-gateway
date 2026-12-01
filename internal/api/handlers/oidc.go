package handlers

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/go-chi/chi/v5"

	oidcauth "github.com/Tuskira/tusk-ai-secured-gateway/internal/auth/oidc"
	"github.com/Tuskira/tusk-ai-secured-gateway/internal/auth/sso"
	applog "github.com/Tuskira/tusk-ai-secured-gateway/internal/log"
)

// OIDC implements single sign-on for console users:
// GET /auth/oidc/{provider}/start and GET /auth/oidc/{provider}/callback.
// Both are public browser navigations, behind the same per-IP lockout as
// POST /auth/login. The protocol (state, nonce, PKCE, the ID-token checks
// and email rules) lives in internal/auth/oidc; this handler maps the
// verified identity to a console user of the provider's tenant and starts
// the same session a password login does (user_sessions row, gw_session
// cookie, CSRF token), with auth_method "oidc".
//
// Every failure redirects to the console login page with
// ?sso_error=<code> (a fixed sso.Code* value, never free text) and is
// audited as login_fail with detail "oidc:<provider>:<code>". Only
// failures after the login state verified count against the caller's IP
// (see countsTowardLockout). Everything after the identity is verified is
// the protocol-neutral path in sso.go, shared with SAML.
type OIDC struct{ Deps }

// Start handles GET /api/v1/auth/oidc/{provider}/start?return_to=<path>:
// sets the sealed login-state cookie and redirects to the issuer's
// authorize endpoint. A return_to that is not a same-origin relative path
// is ignored ("/" is used).
func (h OIDC) Start(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "provider")
	p, ok := h.OIDC.Provider(name)
	if !ok {
		h.ssoRedirectError(w, r, sso.CodeProvider)
		return
	}
	returnTo, ok := sso.CleanReturnTo(r.URL.Query().Get("return_to"))
	if !ok {
		returnTo = "/"
	}
	authURL, cookie, err := h.OIDC.Begin(p, r, returnTo)
	if err != nil {
		applog.From(r.Context()).Warn("sso start failed", "provider", p.Name, "error", err)
		h.ssoRedirectError(w, r, sso.CodeProvider)
		return
	}
	http.SetCookie(w, cookie)
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, authURL, http.StatusFound)
}

// Callback handles GET /api/v1/auth/oidc/{provider}/callback: the IdP's
// redirect back. On success it answers a small page that navigates to
// return_to from the gateway's own origin (see sso.WriteCompletePage for
// why not a 302).
func (h OIDC) Callback(w http.ResponseWriter, r *http.Request) {
	// The login state is single use: cleared on every answer.
	for _, c := range oidcauth.ClearStateCookies() {
		http.SetCookie(w, c)
	}
	w.Header().Set("Cache-Control", "no-store")
	ctx := r.Context()

	name := chi.URLParam(r, "provider")
	p, ok := h.OIDC.Provider(name)
	if !ok {
		// The path segment is caller-controlled: it goes to the log (bounded),
		// never into the audit detail.
		h.ssoFail(w, r, sso.ProtocolOIDC, "", "unknown", "", "", &sso.Error{Code: sso.CodeProvider,
			Err: fmt.Errorf("unknown provider %q", truncate(name, 64))})
		return
	}
	tenant, err := h.ssoTenant(ctx, p.TenantRef)
	if err != nil {
		h.ssoFail(w, r, sso.ProtocolOIDC, "", p.Name, "", "", &sso.Error{Code: sso.CodeProvider, Err: err})
		return
	}

	res, err := h.OIDC.Finish(p, r)
	if err != nil {
		var oe *sso.Error
		if !errors.As(err, &oe) {
			oe = &sso.Error{Code: sso.CodeProvider, Err: err}
		}
		h.ssoFail(w, r, sso.ProtocolOIDC, tenant.ID, p.Name, "", "", oe)
		return
	}
	h.completeSSOLogin(w, r, p.Policy(), tenant, res.Identity, res.ReturnTo)
}
