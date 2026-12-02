package handlers

import (
	"errors"
	"fmt"
	"mime"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/Tuskira/tusk-ai-secured-gateway/internal/api/httpx"
	samlauth "github.com/Tuskira/tusk-ai-secured-gateway/internal/auth/saml"
	"github.com/Tuskira/tusk-ai-secured-gateway/internal/auth/sso"
	applog "github.com/Tuskira/tusk-ai-secured-gateway/internal/log"
)

// SAML implements SAML 2.0 single sign-on for console users (SP-initiated,
// HTTP-POST ACS): GET /auth/saml/{provider}/start, POST
// /auth/saml/{provider}/acs and GET /auth/saml/{provider}/metadata. All
// three are public, behind the same per-IP lockout as POST /auth/login.
// The protocol (login state, AuthnRequest, the response checks and the
// email rules) lives in internal/auth/saml; once it has verified an
// identity, the ACS takes the same path as the OIDC callback
// (completeSSOLogin): user matching, provisioning, link rules, audit,
// session and CSRF, with auth_method "saml".
//
// Every failure redirects to the console login page with
// ?sso_error=<code> (the same fixed sso.Code* values as OIDC) and is
// audited as login_fail with detail "saml:<provider>:<code>".
type SAML struct{ Deps }

// maxACSBody caps the ACS form body (a SAMLResponse is a few KiB; IdPs
// with many attributes or a certificate chain stay far below this).
const maxACSBody = 256 << 10

// Start handles GET /api/v1/auth/saml/{provider}/start?return_to=<path>:
// sets the sealed login-state cookie and redirects to the IdP with an
// HTTP-Redirect AuthnRequest. A return_to that is not a same-origin
// relative path is ignored ("/" is used).
func (h SAML) Start(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "provider")
	p, ok := h.SAML.Provider(name)
	if !ok {
		h.ssoRedirectError(w, r, sso.CodeProvider)
		return
	}
	returnTo, ok := sso.CleanReturnTo(r.URL.Query().Get("return_to"))
	if !ok {
		returnTo = "/"
	}
	u, cookie, err := h.SAML.Begin(p, r, returnTo)
	if err != nil {
		applog.From(r.Context()).Warn("sso start failed", "protocol", sso.ProtocolSAML, "provider", p.Name, "error", err)
		h.ssoRedirectError(w, r, sso.CodeProvider)
		return
	}
	http.SetCookie(w, cookie)
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, u, http.StatusFound)
}

// ACS handles POST /api/v1/auth/saml/{provider}/acs: the IdP's response,
// posted cross-site by the browser. It is guarded by the login state (the
// sealed cookie, the RelayState and InResponseTo), not by the CSRF token.
// On success it answers a small page that navigates to return_to from the
// gateway's own origin (see sso.WriteCompletePage for why not a 302).
//
// The login state is single use, but it is cleared only once Finish has
// opened this browser's state and matched the posted RelayState (success,
// or a refusal with a code other than "state"). Any page can make the
// browser POST here cross-site, and the secure state cookie is
// SameSite=None, so clearing it on a blind POST would let a third party
// break a login in flight.
func (h SAML) ACS(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	ctx := r.Context()

	name := chi.URLParam(r, "provider")
	p, ok := h.SAML.Provider(name)
	if !ok {
		// The path segment is caller-controlled: it goes to the log
		// (bounded), never into the audit detail.
		h.ssoFail(w, r, sso.ProtocolSAML, "", "unknown", "", "", &sso.Error{Code: sso.CodeProvider,
			Err: fmt.Errorf("unknown provider %q", truncate(name, 64))})
		return
	}
	tenant, err := h.ssoTenant(ctx, p.TenantRef)
	if err != nil {
		h.ssoFail(w, r, sso.ProtocolSAML, "", p.Name, "", "", &sso.Error{Code: sso.CodeProvider, Err: err})
		return
	}

	// Malformed or oversized forms fail before the login state verifies,
	// so they never count against the caller's IP.
	r.Body = http.MaxBytesReader(w, r.Body, maxACSBody)
	if mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mt != "application/x-www-form-urlencoded" {
		h.ssoFail(w, r, sso.ProtocolSAML, tenant.ID, p.Name, "", "", sso.Fail(sso.CodeState, "content type %q is not a form", truncate(mt, 64)))
		return
	}
	if err := r.ParseForm(); err != nil {
		h.ssoFail(w, r, sso.ProtocolSAML, tenant.ID, p.Name, "", "", sso.Fail(sso.CodeState, "read form: %v", err))
		return
	}

	res, err := h.SAML.Finish(p, r, tenant.ID)
	if err != nil {
		var se *sso.Error
		if !errors.As(err, &se) {
			se = &sso.Error{Code: sso.CodeProvider, Err: err}
		}
		if se.Code != sso.CodeState {
			clearSAMLState(w)
		}
		h.ssoFail(w, r, sso.ProtocolSAML, tenant.ID, p.Name, "", "", se)
		return
	}
	clearSAMLState(w)
	h.completeSSOLogin(w, r, p.Policy(), tenant, res.Identity, res.ReturnTo)
}

// clearSAMLState deletes both login-state cookies.
func clearSAMLState(w http.ResponseWriter) {
	for _, c := range samlauth.ClearStateCookies() {
		http.SetCookie(w, c)
	}
}

// Metadata handles GET /api/v1/auth/saml/{provider}/metadata: the
// gateway's SP metadata for the IdP admin to import (entity ID, ACS URLs).
func (h SAML) Metadata(w http.ResponseWriter, r *http.Request) {
	p, ok := h.SAML.Provider(chi.URLParam(r, "provider"))
	if !ok {
		httpx.NotFound(w, "unknown SAML provider")
		return
	}
	b, err := p.SPMetadata()
	if err != nil {
		applog.From(r.Context()).Error("saml metadata failed", "provider", p.Name, "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, httpx.TypeInternal, "cannot build SAML metadata")
		return
	}
	w.Header().Set("Content-Type", "application/samlmetadata+xml")
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = w.Write(b)
}
