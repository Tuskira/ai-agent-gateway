package config

import (
	"fmt"
	"strings"
	"time"
)

// The checks every single sign-on protocol's provider config shares (OIDC
// in oidc.go, SAML in saml.go): who lands where, and how users are matched
// and created. Error strings are prefixed with at, the provider's path.

// validateSSOPolicy checks the shared policy keys of one provider.
func validateSSOPolicy(at, tenant string, domains []string, provision, jitRole string, sessionMax, globalMax time.Duration) error {
	if err := validateSSOTarget(at, tenant, domains); err != nil {
		return err
	}
	return validateSSOProvision(at, provision, jitRole, sessionMax, globalMax)
}

// validateSSOTarget checks tenant and allowed_email_domains.
func validateSSOTarget(at, tenant string, domains []string) error {
	if strings.TrimSpace(tenant) == "" {
		return fmt.Errorf("%s: tenant is required", at)
	}
	if len(domains) == 0 {
		return fmt.Errorf("%s: allowed_email_domains is required", at)
	}
	for _, d := range domains {
		if !reOIDCDomain.MatchString(strings.ToLower(d)) {
			return fmt.Errorf("%s: allowed_email_domains entry %q is not a domain name (no wildcards, no trailing dot)", at, d)
		}
	}
	return nil
}

// validateSSOProvision checks provision, jit_role and session_max.
func validateSSOProvision(at, provision, jitRole string, sessionMax, globalMax time.Duration) error {
	switch provision {
	case "", OIDCProvisionExisting:
		if jitRole != "" {
			return fmt.Errorf("%s: jit_role is only valid with provision: jit", at)
		}
	case OIDCProvisionJIT:
		switch jitRole {
		case "", "viewer", "admin":
		default:
			return fmt.Errorf("%s: jit_role %q must be viewer or admin", at, jitRole)
		}
	default:
		return fmt.Errorf("%s: provision %q must be existing or jit", at, provision)
	}
	if sessionMax < 0 || sessionMax > globalMax {
		return fmt.Errorf("%s: session_max (%s) must be between 0 and auth.session_max (%s)", at, sessionMax, globalMax)
	}
	return nil
}
