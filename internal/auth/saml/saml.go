// Package saml implements SAML 2.0 single sign-on for console users: the
// gateway as a service provider for SP-initiated logins. The login starts
// with an AuthnRequest sent over the HTTP-Redirect binding, and the IdP's
// Response comes back to the assertion consumer service (ACS) with the
// HTTP-POST binding. It is built on github.com/crewjam/saml.
//
// This package owns the protocol half, mirroring internal/auth/oidc: the
// per-login state (sealed into a short-lived cookie with a key derived
// from the gateway master key, so any replica can finish a login another
// one started), the AuthnRequest, the Response checks (signature against
// the IdP metadata's certificates, read from what the signature covers;
// audience; time conditions with fixed skew; InResponseTo bound to the
// login started in this browser; Destination and Recipient; one-time use
// across replicas) and the email rules. Mapping the verified identity to a
// console user and starting the session is the API handler's job, the
// same path OIDC uses (internal/api/handlers/sso.go).
//
// Out of scope: IdP-initiated login, encrypted assertions (there is no SP
// key, so they cannot be decrypted and are refused), single logout,
// signed AuthnRequests, and the HTTP-Artifact and SimpleSign bindings.
package saml

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	crewsaml "github.com/crewjam/saml"
	"github.com/crewjam/saml/samlsp"
	dsig "github.com/russellhaering/goxmldsig"
	"golang.org/x/sync/singleflight"

	"github.com/Tuskira/tusk-ai-secured-gateway/internal/auth/sso"
	"github.com/Tuskira/tusk-ai-secured-gateway/internal/config"
	"github.com/Tuskira/tusk-ai-secured-gateway/internal/netguard"
)

const (
	// StateLifetime bounds how long a started login may take.
	StateLifetime = 10 * time.Minute
	// httpTimeout bounds each IdP metadata fetch.
	httpTimeout = 10 * time.Second
	// metadataTTL is how long fetched IdP metadata is used before it is
	// fetched again; a failed refresh keeps the previous one in use.
	metadataTTL = time.Hour
	// metadataRetry is the least time between two failed fetches.
	metadataRetry = 5 * time.Second
	// rotationMinAge is how old fetched metadata must be before a response
	// that fails its signature check triggers a forced refetch (the IdP may
	// have rotated its signing key).
	rotationMinAge = 5 * time.Minute
	// maxMetadataBytes bounds an IdP metadata document.
	maxMetadataBytes = 1 << 20
	// sealInfo is the HKDF info string of the login-state key.
	sealInfo = "gateway saml login state v1"
)

// Provider is one configured SAML identity provider.
type Provider struct {
	Name        string
	DisplayName string
	// TenantRef is the configured tenant (slug or id).
	TenantRef string

	cfg       config.SAMLProvider
	entityID  string // SP entity ID: the audience assertions must name
	acs       []*url.URL
	domains   map[string]bool
	nameIDFmt crewsaml.NameIDFormat
	client    *http.Client
	clock     *dsig.Clock

	// mu guards the metadata cache only; it is never held across a network
	// call. sf collapses concurrent fetches into one. For inline or file
	// metadata md is set at New and never refreshed (static).
	mu        sync.Mutex
	md        *crewsaml.EntityDescriptor
	fetchedAt time.Time
	lastFail  time.Time
	static    bool
	sf        singleflight.Group
}

// Config returns the provider's configuration.
func (p *Provider) Config() config.SAMLProvider { return p.cfg }

// EntityID is the SP entity ID (the audience).
func (p *Provider) EntityID() string { return p.entityID }

// Policy is the user-mapping policy the API handler applies to this
// provider's logins. SAML has no email_verified, and many IdPs let users
// edit the attribute that carries the address, so the address is vouched
// for (VerifiedEmailRequired) only when the provider sets
// trust_email_attribute. Without it, a first login links by email only to
// a user with no usable password; a password user is refused
// (link_required).
func (p *Provider) Policy() sso.Policy {
	return sso.Policy{
		Protocol:              sso.ProtocolSAML,
		Provider:              p.Name,
		TenantRef:             p.TenantRef,
		Provision:             p.cfg.Provision,
		JITRole:               p.cfg.JITRole,
		AllowPlatformAdmin:    p.cfg.AllowPlatformAdmin,
		VerifiedEmailRequired: p.cfg.TrustEmailAttribute,
		SessionMax:            p.cfg.SessionMax,
	}
}

// Service holds every configured provider, the login-state sealer and the
// one-time-use store.
type Service struct {
	providers map[string]*Provider
	order     []*Provider
	sealer    *sso.Sealer
	replay    ReplayStore
	now       func() time.Time
}

// Options configures New. Zero values take the defaults, except Replay,
// which is required.
type Options struct {
	// HTTPClient fetches IdP metadata. Default: a client dialing through
	// the egress guard (internal/netguard), with a 10s timeout and capped
	// redirects that never leave https once on it.
	HTTPClient *http.Client
	// Now and Clock are overridable for tests. Clock drives the SAML
	// library's checks (and Now defaults to it when set).
	Now   func() time.Time
	Clock *dsig.Clock
	// ReadFile reads idp_metadata_file; overridable for tests.
	ReadFile func(string) ([]byte, error)
	// Replay records each accepted assertion so it is accepted once, by
	// any replica. Required.
	Replay ReplayStore
}

// New builds the Service from validated config (config.Config.Validate has
// run). masterKey is the active secret-store master key; the login-state
// key is derived from it with HKDF-SHA256. Inline and file metadata is
// parsed now, so invalid metadata fails startup; metadata URLs are fetched
// on the first login, not here.
func New(providers []config.SAMLProvider, masterKey []byte, opts Options) (*Service, error) {
	if len(masterKey) < 32 {
		return nil, errors.New("saml: master key must be at least 32 bytes")
	}
	if opts.Replay == nil {
		return nil, errors.New("saml: a replay store is required (one-time assertion use)")
	}
	sealer, err := sso.NewSealer(masterKey, sealInfo)
	if err != nil {
		return nil, fmt.Errorf("saml: %w", err)
	}
	if opts.Now == nil {
		if opts.Clock != nil {
			opts.Now = opts.Clock.Now
		} else {
			opts.Now = time.Now
		}
	}
	if opts.ReadFile == nil {
		opts.ReadFile = os.ReadFile
	}
	if opts.HTTPClient == nil {
		opts.HTTPClient = metadataClient(netguard.Transport())
	}
	s := &Service{providers: map[string]*Provider{}, sealer: sealer, replay: opts.Replay, now: opts.Now}
	for _, c := range providers {
		p, err := newProvider(c, opts)
		if err != nil {
			return nil, err
		}
		s.providers[p.Name] = p
		s.order = append(s.order, p)
	}
	return s, nil
}

// metadataClient is the default IdP metadata client over rt: a 10s
// timeout and checkMetadataRedirect.
func metadataClient(rt http.RoundTripper) *http.Client {
	return &http.Client{Transport: rt, Timeout: httpTimeout, CheckRedirect: checkMetadataRedirect}
}

// checkMetadataRedirect caps the redirect chain (netguard.LimitRedirects)
// and refuses a downgrade: the metadata holds the IdP's signing
// certificates, the trust anchor of every login, so a fetch that started
// on https must stay on https. A plain-http hop is followed only when the
// fetch started on plain http (config allows that only on a loopback
// host) and stays on that same host.
func checkMetadataRedirect(req *http.Request, via []*http.Request) error {
	if err := netguard.LimitRedirects(req, via); err != nil {
		return err
	}
	if req.URL.Scheme == "https" {
		return nil
	}
	if first := via[0].URL; req.URL.Scheme == "http" && first.Scheme == "http" && req.URL.Hostname() == first.Hostname() {
		return nil
	}
	return fmt.Errorf("refusing redirect from %s to non-https %s://%s", via[0].URL.Scheme, req.URL.Scheme, req.URL.Host)
}

func newProvider(c config.SAMLProvider, opts Options) (*Provider, error) {
	p := &Provider{
		Name: c.Name, DisplayName: c.DisplayName, TenantRef: strings.TrimSpace(c.Tenant),
		cfg: c, entityID: c.EffectiveSPEntityID(), domains: map[string]bool{},
		client: opts.HTTPClient, clock: opts.Clock,
	}
	if p.DisplayName == "" {
		p.DisplayName = c.Name
	}
	switch c.EffectiveNameIDFormat() {
	case config.SAMLNameIDEmail:
		p.nameIDFmt = crewsaml.EmailAddressNameIDFormat
	case config.SAMLNameIDUnspecified:
		p.nameIDFmt = crewsaml.UnspecifiedNameIDFormat
	default:
		p.nameIDFmt = crewsaml.PersistentNameIDFormat
	}
	for _, d := range c.AllowedEmailDomains {
		p.domains[strings.ToLower(d)] = true
	}
	for _, raw := range c.AllACSURLs() {
		u, err := url.Parse(raw)
		if err != nil {
			return nil, fmt.Errorf("saml provider %s: acs_url: %w", c.Name, err)
		}
		p.acs = append(p.acs, u)
	}
	if len(p.acs) == 0 || p.entityID == "" {
		return nil, fmt.Errorf("saml provider %s: no ACS URL", c.Name)
	}

	var raw []byte
	switch {
	case strings.TrimSpace(c.IdPMetadataXML) != "":
		raw = []byte(c.IdPMetadataXML)
	case c.IdPMetadataFile != "":
		b, err := opts.ReadFile(c.IdPMetadataFile)
		if err != nil {
			return nil, fmt.Errorf("saml provider %s: read idp_metadata_file: %w", c.Name, err)
		}
		raw = b
	}
	if raw != nil {
		if len(raw) > maxMetadataBytes {
			return nil, fmt.Errorf("saml provider %s: IdP metadata is larger than 1 MiB", c.Name)
		}
		md, err := parseMetadata(raw, c.IdPEntityID)
		if err != nil {
			return nil, fmt.Errorf("saml provider %s: IdP metadata: %w", c.Name, err)
		}
		p.md, p.static = md, true
	}
	return p, nil
}

// Providers returns the providers in configuration order.
func (s *Service) Providers() []*Provider {
	if s == nil {
		return nil
	}
	return s.order
}

// Provider returns the named provider.
func (s *Service) Provider(name string) (*Provider, bool) {
	if s == nil {
		return nil, false
	}
	p, ok := s.providers[name]
	return p, ok
}

// StartPath is the gateway path that starts a login with provider name.
func StartPath(name string) string { return config.SAMLStartPath(name) }

// parseMetadata parses IdP metadata. With entityID set, the entity is
// picked out of an aggregate (or a single EntityDescriptor must name it);
// without, the document must be a single EntityDescriptor. The entity must
// be an IdP with at least one signing certificate.
func parseMetadata(data []byte, entityID string) (*crewsaml.EntityDescriptor, error) {
	var (
		md  *crewsaml.EntityDescriptor
		err error
	)
	if entityID != "" {
		md, err = samlsp.ParseMetadataByEntityID(data, entityID)
	} else {
		root, rerr := rootElement(data)
		if rerr != nil {
			return nil, rerr
		}
		if root == "EntitiesDescriptor" {
			return nil, errors.New("the metadata is an aggregate (EntitiesDescriptor); set idp_entity_id to pick the IdP")
		}
		md, err = samlsp.ParseMetadata(data)
	}
	if err != nil {
		return nil, err
	}
	if len(md.IDPSSODescriptors) == 0 {
		return nil, fmt.Errorf("entity %q has no IDPSSODescriptor", md.EntityID)
	}
	if md.EntityID == "" {
		return nil, errors.New("the IdP entity has no entityID")
	}
	if !hasSigningCert(md) {
		return nil, fmt.Errorf("entity %q publishes no signing certificate", md.EntityID)
	}
	return md, nil
}

func hasSigningCert(md *crewsaml.EntityDescriptor) bool {
	for _, d := range md.IDPSSODescriptors {
		for _, k := range d.KeyDescriptors {
			if (k.Use == "" || k.Use == "signing") && len(k.KeyInfo.X509Data.X509Certificates) > 0 &&
				strings.TrimSpace(k.KeyInfo.X509Data.X509Certificates[0].Data) != "" {
				return true
			}
		}
	}
	return false
}

// rootElement returns the local name of the document's root element.
func rootElement(data []byte) (string, error) {
	dec := xml.NewDecoder(bytes.NewReader(data))
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			return "", errors.New("the metadata has no root element")
		}
		if err != nil {
			return "", err
		}
		if se, ok := tok.(xml.StartElement); ok {
			return se.Name.Local, nil
		}
	}
}

// acsFor picks the registered ACS for a login started by r: the one whose
// host is the host r was addressed to (X-Forwarded-Host first, for a
// console behind a proxy), else the first. Only configured URLs are ever
// chosen, so a forged header can at worst pick another registered ACS.
func (p *Provider) acsFor(r *http.Request) *url.URL {
	var hosts []string
	if fh := strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Host"), ",")[0]); fh != "" {
		hosts = append(hosts, fh)
	}
	hosts = append(hosts, r.Host)
	for _, h := range hosts {
		for _, u := range p.acs {
			if strings.EqualFold(u.Host, h) {
				return u
			}
		}
	}
	return p.acs[0]
}

// serviceProvider is the library's ServiceProvider for one request. It is
// built per request because the library compares Recipient (and, as a
// fallback, Destination) with a single AcsURL, and a provider may have
// several: acs is the one the login started with.
func (p *Provider) serviceProvider(md *crewsaml.EntityDescriptor, acs *url.URL) *crewsaml.ServiceProvider {
	return &crewsaml.ServiceProvider{
		EntityID:                    p.entityID,
		AcsURL:                      *acs,
		MetadataURL:                 url.URL{Scheme: acs.Scheme, Host: acs.Host, Path: config.SAMLMetadataPath(p.Name)},
		IDPMetadata:                 md,
		AuthnNameIDFormat:           p.nameIDFmt,
		SendUnspecifiedNameIDFormat: p.nameIDFmt == crewsaml.UnspecifiedNameIDFormat,
		// IdP-initiated login is out of scope: every response must answer
		// the AuthnRequest this browser started.
		AllowIDPInitiated:                false,
		RejectSHA1Signatures:             !p.cfg.AllowSHA1Signatures,
		RejectUnknownConditions:          true,
		LimitRelayStateLength:            true,
		AssertionConsumerServiceBindings: []string{crewsaml.HTTPPostBinding},
		MetadataOmitValidUntil:           true,
		Clock:                            p.clock,
		// No Key, Certificate or DecryptionKeys: AuthnRequests are
		// unsigned, and an EncryptedAssertion cannot be decrypted, so it
		// is refused.
	}
}
