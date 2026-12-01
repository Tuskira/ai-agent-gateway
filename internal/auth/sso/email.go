package sso

import (
	"errors"
	"fmt"
	"strings"
)

// NormalizeEmail lowercases an email claim or attribute and checks it:
// printable ASCII with no spaces, exactly one "@" with a non-empty local
// part, at most 254 bytes, and a domain that is exactly one of allowed
// (already lowercase). Subdomains, a trailing dot and IDN look-alikes
// therefore never match.
func NormalizeEmail(raw string, allowed map[string]bool) (string, error) {
	if raw == "" {
		return "", errors.New("no email claim")
	}
	if len(raw) > 254 {
		return "", errors.New("email longer than 254 bytes")
	}
	for i := 0; i < len(raw); i++ {
		if c := raw[i]; c <= 0x20 || c >= 0x7f {
			return "", errors.New("email contains a space, control or non-ASCII character")
		}
	}
	email := strings.ToLower(raw)
	if strings.Count(email, "@") != 1 {
		return "", errors.New("email must contain exactly one @")
	}
	local, domain, _ := strings.Cut(email, "@")
	if local == "" || domain == "" {
		return "", errors.New("email has an empty local part or domain")
	}
	if !allowed[domain] {
		return "", fmt.Errorf("email domain %q is not allowed", domain)
	}
	return email, nil
}
