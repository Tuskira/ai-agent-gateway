package sso

import "time"

// Protocols, as Policy.Protocol: the audit-detail prefix and the session's
// auth_method.
const (
	ProtocolOIDC = "oidc"
	ProtocolSAML = "saml"
)

// Identity is a verified login from any protocol, as the handler needs it.
type Identity struct {
	// Provider is the configured provider name.
	Provider string
	// Issuer is the OIDC issuer URL or the SAML IdP entity ID.
	Issuer string
	// Subject is the stable user id at the issuer (OIDC sub, SAML NameID
	// or subject_attribute).
	Subject string
	// Email is lowercased and passed the provider's domain rule.
	Email         string
	EmailVerified bool
	// Name is the display name for a new user ("" when unknown).
	Name string
}

// Policy is the per-provider user-mapping policy the shared handler path
// applies to a verified Identity.
type Policy struct {
	// Protocol is ProtocolOIDC or ProtocolSAML.
	Protocol string
	// Provider is the provider name.
	Provider string
	// TenantRef is the configured tenant (slug or id).
	TenantRef string
	// Provision is config.OIDCProvisionExisting or config.OIDCProvisionJIT.
	Provision string
	// JITRole is the role of a just-in-time user ("" = viewer).
	JITRole            string
	AllowPlatformAdmin bool
	// VerifiedEmailRequired: false only when the provider accepts an
	// unverified email (see config.OIDCProvider.RequireVerifiedEmail).
	VerifiedEmailRequired bool
	// SessionMax caps the session lifetime below the global one (0 = none).
	SessionMax time.Duration
}
