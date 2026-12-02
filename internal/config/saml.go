package config

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// SAML configures SAML 2.0 single sign-on for console users
// (internal/auth/saml): the gateway is a service provider for
// SP-initiated logins, receiving the IdP's response with the HTTP-POST
// binding, and each provider adds a "Sign in with ..." button to the
// console login page next to the OIDC ones. With no providers SAML is off.
//
// Like auth.oidc.providers, the list is set from the YAML file or, as one
// value, from GATEWAY_AUTH_SAML_PROVIDERS holding a JSON array of provider
// objects (the same keys as the YAML).
type SAML struct {
	Providers []SAMLProvider `yaml:"providers" env:"json"`
}

// SAMLProvider is one SAML identity provider users can sign in with.
type SAMLProvider struct {
	// Name is the provider's slug, used in its URLs
	// (/api/v1/auth/saml/<name>/start, .../acs, .../metadata) and recorded
	// on identity links and audit rows. Lowercase letters, digits and "-";
	// unique across auth.oidc.providers and auth.saml.providers.
	Name string `yaml:"name"`
	// DisplayName is the button label ("Sign in with <display_name>").
	// Defaults to Name.
	DisplayName string `yaml:"display_name"`

	// The IdP's metadata, from exactly one of: IdPMetadataURL (https, or
	// http on a loopback host; fetched on the first login and refreshed
	// hourly), IdPMetadataXML (the XML inline, at most 1 MiB) or
	// IdPMetadataFile (a path read at startup). Its signing certificates
	// are the only keys a response may be signed with.
	IdPMetadataURL  string `yaml:"idp_metadata_url"`
	IdPMetadataXML  string `yaml:"idp_metadata_xml"`
	IdPMetadataFile string `yaml:"idp_metadata_file"`
	// IdPEntityID picks the IdP out of an aggregate (EntitiesDescriptor)
	// and pins it: metadata that names another entity is refused. Optional
	// for metadata holding a single EntityDescriptor; required for an
	// aggregate.
	IdPEntityID string `yaml:"idp_entity_id"`

	// SPEntityID is the gateway's entity ID at the IdP: the audience every
	// assertion must name. Default <scheme://host of the first ACS
	// URL>/api/v1/auth/saml/<name>/metadata (the SP metadata URL).
	SPEntityID string `yaml:"sp_entity_id"`
	// ACSURL is the assertion consumer service URL registered at the IdP:
	// <console origin>/api/v1/auth/saml/<name>/acs, exactly. ACSURLs adds
	// further ones when the console is reachable on several hosts; a login
	// uses the one whose host is the host it started on (the first one
	// when none matches), as OIDC's redirect_url(s) do.
	ACSURL  string   `yaml:"acs_url"`
	ACSURLs []string `yaml:"acs_urls"`

	// NameIDFormat requested in the AuthnRequest: "persistent" (default),
	// "email" or "unspecified". A transient NameID cannot identify a user
	// across logins, so it is refused unless SubjectAttribute is set.
	NameIDFormat string `yaml:"name_id_format"`
	// SubjectAttribute, when set, names the attribute holding the stable
	// user id recorded on the identity link instead of the NameID (needed
	// when the IdP only issues transient NameIDs).
	SubjectAttribute string `yaml:"subject_attribute"`
	// EmailAttribute is the Name (exact match, not FriendlyName) of the
	// attribute holding the user's address, matched against usernames and
	// allowed_email_domains. Default "email". It must hold exactly one
	// value. SAML has no email_verified: map it to an attribute users
	// cannot edit at the IdP.
	EmailAttribute string `yaml:"email_attribute"`
	// TrustEmailAttribute declares that users cannot change the
	// email_attribute value at the IdP, so a first login may link by email
	// to a console user who has a usable password. Default false: a first
	// login links by email only to users without a usable password
	// (created SSO-only, or just in time), and a user with a password is
	// refused (link_required) until an admin makes the user SSO-only or
	// sets this. It plays the part of OIDC's email_verified, which SAML
	// does not have.
	TrustEmailAttribute bool `yaml:"trust_email_attribute"`
	// NameAttribute, optional, gives a just-in-time user's display name.
	NameAttribute string `yaml:"name_attribute"`
	// AllowSHA1Signatures accepts rsa-sha1 / sha1 XML signatures. Default
	// false: they are refused.
	AllowSHA1Signatures bool `yaml:"allow_sha1_signatures"`

	// Tenant, AllowedEmailDomains, Provision, JITRole, AllowPlatformAdmin
	// and SessionMax mean exactly what they mean for an OIDC provider.
	Tenant              string        `yaml:"tenant"`
	AllowedEmailDomains []string      `yaml:"allowed_email_domains"`
	Provision           string        `yaml:"provision"`
	JITRole             string        `yaml:"jit_role"`
	AllowPlatformAdmin  bool          `yaml:"allow_platform_admin"`
	SessionMax          time.Duration `yaml:"session_max"`
}

// NameID formats (name_id_format).
const (
	SAMLNameIDPersistent  = "persistent"
	SAMLNameIDEmail       = "email"
	SAMLNameIDUnspecified = "unspecified"
)

// maxSAMLMetadataXML bounds idp_metadata_xml (and a fetched or read
// metadata document).
const maxSAMLMetadataXML = 1 << 20

// AllACSURLs is ACSURL followed by ACSURLs.
func (p SAMLProvider) AllACSURLs() []string {
	out := make([]string, 0, 1+len(p.ACSURLs))
	if p.ACSURL != "" {
		out = append(out, p.ACSURL)
	}
	return append(out, p.ACSURLs...)
}

// EmailAttributeName is the effective email_attribute.
func (p SAMLProvider) EmailAttributeName() string {
	if p.EmailAttribute == "" {
		return "email"
	}
	return p.EmailAttribute
}

// EffectiveNameIDFormat is the effective name_id_format.
func (p SAMLProvider) EffectiveNameIDFormat() string {
	if p.NameIDFormat == "" {
		return SAMLNameIDPersistent
	}
	return p.NameIDFormat
}

// EffectiveSPEntityID is the effective sp_entity_id: the configured one,
// else the SP metadata URL on the first ACS URL's origin ("" when there is
// no valid ACS URL).
func (p SAMLProvider) EffectiveSPEntityID() string {
	if p.SPEntityID != "" {
		return p.SPEntityID
	}
	acs := p.AllACSURLs()
	if len(acs) == 0 {
		return ""
	}
	u, err := url.Parse(acs[0])
	if err != nil || u.Host == "" {
		return ""
	}
	return u.Scheme + "://" + u.Host + SAMLMetadataPath(p.Name)
}

// SAMLStartPath, SAMLACSPath and SAMLMetadataPath are the gateway paths of
// a SAML provider's routes.
func SAMLStartPath(name string) string    { return "/api/v1/auth/saml/" + name + "/start" }
func SAMLACSPath(name string) string      { return "/api/v1/auth/saml/" + name + "/acs" }
func SAMLMetadataPath(name string) string { return "/api/v1/auth/saml/" + name + "/metadata" }

// reSAMLAttribute is longer than reOIDCClaim and allows "#": attribute
// names are often URIs, e.g.
// http://schemas.xmlsoap.org/ws/2005/05/identity/claims/emailaddress.
var reSAMLAttribute = regexp.MustCompile(`^[A-Za-z0-9_:./#-]{1,256}$`)

// validate checks every provider; globalSessionMax is auth.session_max.
func (s SAML) validate(globalSessionMax time.Duration) error {
	seen := map[string]bool{}
	for i, p := range s.Providers {
		at := fmt.Sprintf("auth.saml.providers[%d]", i)
		if !reOIDCName.MatchString(p.Name) {
			return fmt.Errorf("%s: name %q must match %s", at, p.Name, reOIDCName)
		}
		at = fmt.Sprintf("auth.saml.providers[%s]", p.Name)
		if seen[p.Name] {
			return fmt.Errorf("%s: duplicate provider name", at)
		}
		seen[p.Name] = true
		if len(p.DisplayName) > 64 {
			return fmt.Errorf("%s: display_name is longer than 64 bytes", at)
		}

		sources := 0
		for _, v := range []string{p.IdPMetadataURL, p.IdPMetadataXML, p.IdPMetadataFile} {
			if strings.TrimSpace(v) != "" {
				sources++
			}
		}
		if sources != 1 {
			return fmt.Errorf("%s: set exactly one of idp_metadata_url, idp_metadata_xml and idp_metadata_file", at)
		}
		if p.IdPMetadataURL != "" {
			if err := checkSAMLMetadataURL(p.IdPMetadataURL); err != nil {
				return fmt.Errorf("%s: %w", at, err)
			}
		}
		if len(p.IdPMetadataXML) > maxSAMLMetadataXML {
			return fmt.Errorf("%s: idp_metadata_xml is larger than 1 MiB", at)
		}
		if p.IdPEntityID != "" && (strings.TrimSpace(p.IdPEntityID) == "" || len(p.IdPEntityID) > 1024) {
			return fmt.Errorf("%s: idp_entity_id must be non-blank and at most 1024 bytes", at)
		}
		if p.SPEntityID != "" {
			u, err := url.Parse(p.SPEntityID)
			if err != nil || u.Scheme == "" || len(p.SPEntityID) > 1024 || strings.ContainsAny(p.SPEntityID, " \t\r\n") {
				return fmt.Errorf("%s: sp_entity_id %q must be an absolute URI (a URL or URN) of at most 1024 bytes with no whitespace", at, p.SPEntityID)
			}
		}

		urls := p.AllACSURLs()
		if len(urls) == 0 {
			return fmt.Errorf("%s: acs_url is required", at)
		}
		for _, raw := range urls {
			u, err := checkOIDCURL("acs_url", raw)
			if err != nil {
				return fmt.Errorf("%s: %w", at, err)
			}
			if want := SAMLACSPath(p.Name); u.Path != want {
				return fmt.Errorf("%s: acs_url %q must have the path %s", at, raw, want)
			}
		}

		switch p.NameIDFormat {
		case "", SAMLNameIDPersistent, SAMLNameIDEmail, SAMLNameIDUnspecified:
		default:
			return fmt.Errorf("%s: name_id_format %q must be persistent, email or unspecified", at, p.NameIDFormat)
		}
		for _, a := range [][2]string{{"subject_attribute", p.SubjectAttribute}, {"email_attribute", p.EmailAttribute}, {"name_attribute", p.NameAttribute}} {
			if a[1] != "" && !reSAMLAttribute.MatchString(a[1]) {
				return fmt.Errorf("%s: %s %q must match %s", at, a[0], a[1], reSAMLAttribute)
			}
		}

		if err := validateSSOPolicy(at, p.Tenant, p.AllowedEmailDomains, p.Provision, p.JITRole, p.SessionMax, globalSessionMax); err != nil {
			return err
		}
	}
	return nil
}

// checkSAMLMetadataURL is checkOIDCURL except that a query string is
// allowed: Entra ID publishes an application's metadata (with that
// application's own signing certificate) only at
// .../federationmetadata.xml?appid=<application id>.
func checkSAMLMetadataURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.Fragment != "" {
		return fmt.Errorf("idp_metadata_url %q must be an absolute URL with no userinfo or fragment", raw)
	}
	u.RawQuery = ""
	_, err = checkOIDCURL("idp_metadata_url", u.String())
	return err
}

// validateSSONames refuses a provider name used by both protocols: names
// key the identity links, the audit detail and the login page's buttons.
func validateSSONames(o OIDC, s SAML) error {
	oidcNames := map[string]bool{}
	for _, p := range o.Providers {
		oidcNames[p.Name] = true
	}
	for _, p := range s.Providers {
		if oidcNames[p.Name] {
			return fmt.Errorf("auth.saml.providers[%s]: the name is also used by auth.oidc.providers; provider names must be unique across both", p.Name)
		}
	}
	return nil
}
