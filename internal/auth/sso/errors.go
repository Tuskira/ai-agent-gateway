// Package sso holds what every single sign-on protocol (internal/auth/oidc,
// internal/auth/saml) shares: the fixed failure codes and Error, the
// verified Identity and the per-provider Policy the API handler applies to
// it, email normalization, the return_to and completion-page helpers, and
// the login-state cookie Sealer.
package sso

import "fmt"

// Failure codes. A failed login is redirected to the console login page
// with ?sso_error=<code> -- one of these fixed values, never free text --
// and audited with the same code.
const (
	CodeState      = "state"      // missing, expired, tampered or mismatched login state
	CodeToken      = "token"      // the IdP's answer (code exchange, ID token, SAML response) failed a check
	CodeDomain     = "domain"     // no email, a malformed one, or a domain not allowed
	CodeUnverified = "unverified" // email_verified is not true (and is required)
	CodeIdP        = "idp"        // the token does not show the required upstream IdP
	CodeNoUser     = "no_user"    // no matching console user (provision: existing)
	CodeDisabled   = "disabled"   // the user is disabled
	CodeLinked     = "linked"     // the user is already linked to another identity
	// CodeLinkRequired: the email is not verified and the matching user
	// has a usable password, so the unverified email may not link to it.
	CodeLinkRequired = "link_required"
	CodeRole         = "role"     // a platform-admin, and the provider does not allow it
	CodeProvider     = "provider" // unknown provider, IdP unreachable or returned an error, misconfiguration
)

// Error is a failed login: Code is what the user and the audit trail see,
// Err (never shown to the user) is for the server log.
type Error struct {
	Code string
	Err  error
}

func (e *Error) Error() string {
	if e.Err == nil {
		return "sso: " + e.Code
	}
	return "sso: " + e.Code + ": " + e.Err.Error()
}

func (e *Error) Unwrap() error { return e.Err }

// Fail builds an *Error with a formatted log detail.
func Fail(code string, format string, args ...any) *Error {
	return &Error{Code: code, Err: fmt.Errorf(format, args...)}
}
