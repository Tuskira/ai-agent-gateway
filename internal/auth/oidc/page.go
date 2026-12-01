package oidc

import (
	"net/http"

	"github.com/Tuskira/tusk-ai-secured-gateway/internal/auth/sso"
)

// CleanReturnTo validates where to send the user after a login (see
// sso.CleanReturnTo).
func CleanReturnTo(raw string) (string, bool) { return sso.CleanReturnTo(raw) }

// LoginErrorPath is the console login page carrying a failure code.
func LoginErrorPath(code string) string { return sso.LoginErrorPath(code) }

// WriteCompletePage answers a successful callback (see
// sso.WriteCompletePage for why it is a page and not a 302).
func WriteCompletePage(w http.ResponseWriter, returnTo string) { sso.WriteCompletePage(w, returnTo) }
