package saml

import (
	"crypto/subtle"
	"errors"
	"fmt"
	"net/http"
	"strings"

	crewsaml "github.com/crewjam/saml"

	"github.com/Tuskira/tusk-ai-secured-gateway/internal/auth/sso"
)

// Login-state cookie names. On an https ACS the cookie carries the __Host-
// prefix (Secure, Path=/, no Domain: a sibling host or a plain-http
// response cannot plant or overwrite it); a plain-http loopback ACS
// cannot use the prefix and gets the bare name.
//
// Unlike the OIDC state cookie (SameSite=Lax), the secure one is
// SameSite=None: the IdP delivers its response as a cross-site POST, and a
// browser sends a Lax cookie cross-site only on a top-level GET. A forged
// cross-site POST that carries the victim's cookie still fails: the
// RelayState must equal a 256-bit random value sealed in the cookie, the
// assertion's InResponseTo must equal the request ID sealed in it, and the
// assertion must be signed by the IdP. The plain cookie has no SameSite
// attribute (None without Secure is rejected by browsers); Chrome then
// treats it as Lax but still sends it on a cross-site POST within two
// minutes of setting it, so a plain-http (dev) login must finish within
// two minutes in Chrome.
const (
	StateCookieSecure = "__Host-gw_saml"
	StateCookiePlain  = "gw_saml"
)

// loginState is everything the ACS needs, sealed into the cookie.
type loginState struct {
	Provider  string `json:"p"`
	RequestID string `json:"i"` // the AuthnRequest ID: InResponseTo must equal it
	Relay     string `json:"s"` // the RelayState value (43 chars, 32 random bytes)
	ReturnTo  string `json:"r"`
	ACSURL    string `json:"u"` // the ACS the login started with: Recipient / Destination
	Expires   int64  `json:"e"` // unix seconds
}

func cookieNameFor(secure bool) string {
	if secure {
		return StateCookieSecure
	}
	return StateCookiePlain
}

// Begin starts a login with p for the request r. returnTo must already be
// validated (sso.CleanReturnTo). It returns the IdP URL to redirect to (an
// HTTP-Redirect AuthnRequest with a RelayState) and the login-state cookie
// to set on that redirect.
func (s *Service) Begin(p *Provider, r *http.Request, returnTo string) (string, *http.Cookie, error) {
	md, err := p.metadata(s.now(), false)
	if err != nil {
		return "", nil, &sso.Error{Code: sso.CodeProvider, Err: fmt.Errorf("IdP metadata: %w", err)}
	}
	acs := p.acsFor(r)
	sp := p.serviceProvider(md, acs)
	// HTTP-Redirect only: the HTTP-POST AuthnRequest is an auto-submitting
	// page with an inline script, which the console's CSP blocks.
	loc := sp.GetSSOBindingLocation(crewsaml.HTTPRedirectBinding)
	if loc == "" {
		return "", nil, sso.Fail(sso.CodeProvider, "the IdP metadata has no HTTP-Redirect SingleSignOnService")
	}
	req, err := sp.MakeAuthenticationRequest(loc, crewsaml.HTTPRedirectBinding, crewsaml.HTTPPostBinding)
	if err != nil {
		return "", nil, &sso.Error{Code: sso.CodeProvider, Err: fmt.Errorf("make AuthnRequest: %w", err)}
	}
	relay, err := sso.RandomString()
	if err != nil {
		return "", nil, err
	}
	st := &loginState{
		Provider: p.Name, RequestID: req.ID, Relay: relay, ReturnTo: returnTo,
		ACSURL: acs.String(), Expires: s.now().Add(StateLifetime).Unix(),
	}
	u, err := req.Redirect(st.Relay, sp)
	if err != nil {
		return "", nil, &sso.Error{Code: sso.CodeProvider, Err: fmt.Errorf("encode AuthnRequest: %w", err)}
	}

	secure := acs.Scheme == "https"
	name := cookieNameFor(secure)
	value, err := s.sealer.Seal(st, name)
	if err != nil {
		return "", nil, err
	}
	cookie := &http.Cookie{
		Name: name, Value: value, Path: "/", MaxAge: int(StateLifetime.Seconds()),
		HttpOnly: true, Secure: secure,
	}
	if secure {
		cookie.SameSite = http.SameSiteNoneMode
	}
	return u.String(), cookie, nil
}

// ClearStateCookies returns the cookies that delete both login-state cookie
// names (with the attributes they were set with, so the browser matches
// them); the ACS sets them once this browser's login state has been
// opened and matched (never on a refusal with code "state", which any
// third-party page can provoke).
func ClearStateCookies() []*http.Cookie {
	return []*http.Cookie{
		{Name: StateCookieSecure, Value: "", Path: "/", MaxAge: -1, HttpOnly: true, Secure: true, SameSite: http.SameSiteNoneMode},
		{Name: StateCookiePlain, Value: "", Path: "/", MaxAge: -1, HttpOnly: true},
	}
}

// readState finds and opens the login-state cookie of an ACS POST and
// checks it belongs to p, is unexpired, and matches the posted RelayState.
// r.ParseForm must have run.
func (s *Service) readState(p *Provider, r *http.Request) (*loginState, error) {
	var (
		st   *loginState
		name string
	)
	for _, n := range []string{StateCookieSecure, StateCookiePlain} {
		c, err := r.Cookie(n)
		if err != nil || c.Value == "" {
			continue
		}
		var got loginState
		if err := s.sealer.Open(c.Value, n, &got); err == nil {
			st, name = &got, n
			break
		}
	}
	if st == nil {
		return nil, errors.New("no valid login-state cookie")
	}
	// An https login's state only counts from the __Host- cookie: a plain
	// cookie could have been planted over http.
	if strings.HasPrefix(st.ACSURL, "https://") && name != StateCookieSecure {
		return nil, errors.New("https login state in a non-__Host- cookie")
	}
	if st.Provider != p.Name {
		return nil, fmt.Errorf("login state is for provider %q", st.Provider)
	}
	if s.now().Unix() >= st.Expires {
		return nil, errors.New("login state expired")
	}
	got := r.PostForm.Get("RelayState")
	if got == "" || subtle.ConstantTimeCompare([]byte(got), []byte(st.Relay)) != 1 {
		return nil, errors.New("RelayState does not match")
	}
	return st, nil
}
