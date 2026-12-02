package saml

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	crewsaml "github.com/crewjam/saml"

	"github.com/Tuskira/tusk-ai-secured-gateway/internal/auth/sso"
)

// Result is a completed login: the verified identity plus where the user
// wanted to go.
type Result struct {
	Identity *sso.Identity
	ReturnTo string
}

// maxSubjectBytes bounds the NameID or subject attribute value.
const maxSubjectBytes = 512

// unsupportedBindingFields are form fields of the bindings this ACS does
// not accept: HTTP-Artifact (which would make the gateway call the IdP)
// and HTTP-POST-SimpleSign.
var unsupportedBindingFields = []string{"SAMLart", "SigAlg", "Signature"}

// Finish completes a login on the ACS POST r. The caller has capped the
// body and called r.ParseForm; only the posted form is read, never the
// query string. tenantID scopes the one-time-use record. Every failure is
// an *sso.Error whose Code is one of the sso.Code* values. On success the
// identity's subject and email come from an assertion that passed every
// check; mapping it to a user is up to the caller.
func (s *Service) Finish(p *Provider, r *http.Request, tenantID string) (*Result, error) {
	st, err := s.readState(p, r)
	if err != nil {
		return nil, &sso.Error{Code: sso.CodeState, Err: err}
	}
	for _, f := range unsupportedBindingFields {
		if _, ok := r.PostForm[f]; ok {
			return nil, sso.Fail(sso.CodeToken, "only the HTTP-POST binding is supported (the form has %s)", f)
		}
	}
	raw := r.PostForm.Get("SAMLResponse")
	if raw == "" {
		return nil, sso.Fail(sso.CodeToken, "no SAMLResponse")
	}
	// Some IdPs wrap the base64 value.
	raw = strings.Map(func(c rune) rune {
		if c == '\r' || c == '\n' || c == '\t' || c == ' ' {
			return -1
		}
		return c
	}, raw)
	xmlBytes, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		return nil, sso.Fail(sso.CodeToken, "SAMLResponse is not base64")
	}
	acs, err := url.Parse(st.ACSURL)
	if err != nil {
		return nil, &sso.Error{Code: sso.CodeState, Err: fmt.Errorf("login state ACS URL: %w", err)}
	}

	now := s.now()
	md, err := p.metadata(now, false)
	if err != nil {
		return nil, &sso.Error{Code: sso.CodeProvider, Err: fmt.Errorf("IdP metadata: %w", err)}
	}
	a, err := s.parse(p, r, tenantID, md, acs, st.RequestID, xmlBytes)
	if err != nil && signingKeyMayHaveRotated(err) {
		// The IdP may have rotated its signing key since the metadata was
		// fetched: refetch it once and retry. Safe for one-time use: the
		// replay record is written only after every other check passed,
		// so the failed attempt recorded nothing.
		if age, fromURL := p.metadataAge(now); fromURL && age >= rotationMinAge {
			if md2, ferr := p.metadata(now, true); ferr == nil && md2 != md {
				md = md2
				a, err = s.parse(p, r, tenantID, md, acs, st.RequestID, xmlBytes)
			}
		}
	}
	if err != nil {
		return nil, classify(err)
	}
	ident, err := p.identity(a, md.EntityID)
	if err != nil {
		return nil, err
	}
	return &Result{Identity: ident, ReturnTo: st.ReturnTo}, nil
}

// parse runs the library's checks on the decoded Response. It never uses
// ServiceProvider.ParseResponse, which would also resolve an HTTP-Artifact
// (an outbound call) and accept SimpleSign.
func (s *Service) parse(p *Provider, r *http.Request, tenantID string, md *crewsaml.EntityDescriptor, acs *url.URL, requestID string, xmlBytes []byte) (*crewsaml.Assertion, error) {
	sp := p.serviceProvider(md, acs)
	sp.ReplayCache = &replayCache{ctx: r.Context(), st: s.replay, tenantID: tenantID, provider: p.Name, issuer: md.EntityID, now: s.now}
	return sp.ParseXMLResponse(xmlBytes, []string{requestID}, *acs)
}

// privateErr is the library's reason for a refused response. Its
// InvalidResponseError also carries the whole response (with personal
// data), which must never be logged, so only PrivateErr is kept.
func privateErr(err error) error {
	var ire *crewsaml.InvalidResponseError
	if errors.As(err, &ire) && ire.PrivateErr != nil {
		return ire.PrivateErr
	}
	return err
}

func signingKeyMayHaveRotated(err error) bool {
	inner := privateErr(err)
	return errors.Is(inner, crewsaml.ErrInvalidSignature) || errors.Is(inner, crewsaml.ErrUntrustedCertificate)
}

// classify maps a refused response to its failure code: "provider" when
// the IdP answered with a non-Success status (the user cancelled, or the
// IdP refused them; like OIDC's ?error=) or the replay store failed (not
// the caller's doing), "token" for everything else (signature or wrapping,
// untrusted certificate, SHA-1, audience, Destination, Recipient,
// InResponseTo, time conditions, Issuer, unknown condition, encrypted
// assertion, malformed XML, replayed assertion).
func classify(err error) *sso.Error {
	inner := privateErr(err)
	var bad crewsaml.ErrBadStatus
	switch {
	case errors.As(inner, &bad):
		return &sso.Error{Code: sso.CodeProvider, Err: fmt.Errorf("the IdP answered status %q", truncate(bad.Status, 128))}
	case errors.Is(inner, errReplayStore):
		return &sso.Error{Code: sso.CodeProvider, Err: inner}
	default:
		return &sso.Error{Code: sso.CodeToken, Err: inner}
	}
}

// identity reads the verified identity from the assertion the library
// returned (never from the raw XML): the subject from the NameID or
// subject_attribute, the email from email_attribute.
func (p *Provider) identity(a *crewsaml.Assertion, issuer string) (*sso.Identity, error) {
	var subject string
	if attr := p.cfg.SubjectAttribute; attr != "" {
		vals := attributeValues(a, attr)
		if len(vals) != 1 || vals[0] == "" || len(vals[0]) > maxSubjectBytes {
			return nil, sso.Fail(sso.CodeToken, "subject attribute %q must hold exactly one non-empty value of at most %d bytes (has %d values)",
				attr, maxSubjectBytes, len(vals))
		}
		subject = vals[0]
	} else {
		if a.Subject == nil || a.Subject.NameID == nil || strings.TrimSpace(a.Subject.NameID.Value) == "" {
			return nil, sso.Fail(sso.CodeToken, "the assertion has no NameID")
		}
		n := a.Subject.NameID
		if n.Format == string(crewsaml.TransientNameIDFormat) {
			return nil, sso.Fail(sso.CodeToken, "transient NameID cannot identify a user; configure a persistent NameID or subject_attribute")
		}
		// The library does not enforce the requested NameIDPolicy, and an
		// email or unspecified NameID is often the user's (mutable,
		// reusable) address: keyed on it, a recycled address would sign in
		// as the old link's user. Only persistent, or the format the
		// provider explicitly asks for, is accepted.
		format := n.Format
		if format == "" {
			format = string(crewsaml.UnspecifiedNameIDFormat) // saml-core 2.2.2: absent means unspecified
		}
		if format != string(crewsaml.PersistentNameIDFormat) && format != string(p.nameIDFmt) {
			return nil, sso.Fail(sso.CodeToken, "NameID format %q is not the configured %q; configure the IdP for persistent NameIDs, set subject_attribute, or set name_id_format",
				truncate(format, 128), p.nameIDFmt)
		}
		if len(n.Value) > maxSubjectBytes {
			return nil, sso.Fail(sso.CodeToken, "NameID is longer than %d bytes", maxSubjectBytes)
		}
		subject = n.Value
	}

	attr := p.cfg.EmailAttributeName()
	vals := attributeValues(a, attr)
	if len(vals) != 1 || vals[0] == "" {
		return nil, sso.Fail(sso.CodeDomain, "email attribute %q must hold exactly one non-empty value (has %d values)", attr, len(vals))
	}
	email, err := sso.NormalizeEmail(vals[0], p.domains)
	if err != nil {
		return nil, &sso.Error{Code: sso.CodeDomain, Err: err}
	}
	var name string
	if na := p.cfg.NameAttribute; na != "" {
		if v := attributeValues(a, na); len(v) > 0 {
			name = v[0]
		}
	}
	return &sso.Identity{
		Provider: p.Name, Issuer: issuer, Subject: subject,
		Email: email, EmailVerified: p.cfg.TrustEmailAttribute, Name: name,
	}, nil
}

// attributeValues returns every value of the attributes named name (exact
// Name match, not FriendlyName) across the assertion's statements.
func attributeValues(a *crewsaml.Assertion, name string) []string {
	var out []string
	for _, st := range a.AttributeStatements {
		for _, at := range st.Attributes {
			if at.Name != name {
				continue
			}
			for _, v := range at.Values {
				out = append(out, strings.TrimSpace(v.Value))
			}
		}
	}
	return out
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
