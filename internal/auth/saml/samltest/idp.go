// Package samltest is a local SAML identity provider for unit tests: a
// fresh RSA key and self-signed certificate, metadata served by a real
// HTTP server (httptest), and Responses built with the crewjam/saml types
// and signed with real XML signatures (goxmldsig), the way an IdP signs
// them. Hooks shape or tamper with a Response to exercise every check the
// service provider makes. It stands in for no particular vendor; the
// end-to-end test (test/e2e) runs against a real Keycloak instead.
package samltest

import (
	"bytes"
	"compress/flate"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/xml"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/beevik/etree"
	crewsaml "github.com/crewjam/saml"
	"github.com/crewjam/saml/xmlenc"
	dsig "github.com/russellhaering/goxmldsig"
)

// IdP is the test identity provider.
type IdP struct {
	// EntityID is the IdP's entity ID (its metadata URL).
	EntityID string
	// SSOURL is its single sign-on endpoint (never called: Respond reads
	// the AuthnRequest from the redirect URL directly).
	SSOURL string

	now func() time.Time
	srv *httptest.Server

	mu   sync.Mutex
	key  *rsa.PrivateKey
	cert *x509.Certificate
	// published is the certificate the metadata serves (normally cert).
	published *x509.Certificate
	hits      int
	// failMetadata makes the metadata endpoint answer 500; metadataBody,
	// when set, is served instead of the real metadata; noRedirect drops
	// the HTTP-Redirect SSO endpoint (see the Set* methods).
	failMetadata bool
	metadataBody []byte
	noRedirect   bool
}

// New starts an IdP whose clock is now (time.Now when nil).
func New(t *testing.T, now func() time.Time) *IdP {
	t.Helper()
	if now == nil {
		now = time.Now
	}
	i := &IdP{now: now}
	i.key, i.cert = NewKeyPair(t, now())
	i.published = i.cert
	i.srv = httptest.NewServer(http.HandlerFunc(i.serveMetadata))
	t.Cleanup(i.srv.Close)
	i.EntityID = i.srv.URL + "/metadata"
	i.SSOURL = i.srv.URL + "/sso"
	return i
}

// NewKeyPair generates an RSA-2048 key and a self-signed certificate valid
// around now.
func NewKeyPair(t *testing.T, now time.Time) (*rsa.PrivateKey, *x509.Certificate) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	serial, _ := rand.Int(rand.Reader, big.NewInt(1<<62))
	tmpl := &x509.Certificate{
		SerialNumber: serial, Subject: pkix.Name{CommonName: "samltest idp"},
		NotBefore: now.Add(-24 * time.Hour), NotAfter: now.Add(365 * 24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return key, cert
}

// MetadataURL is where the IdP serves its metadata.
func (i *IdP) MetadataURL() string { return i.srv.URL + "/metadata" }

// MetadataHits counts metadata fetches.
func (i *IdP) MetadataHits() int {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.hits
}

// SetFailMetadata makes metadata fetches fail (HTTP 500) or succeed.
func (i *IdP) SetFailMetadata(fail bool) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.failMetadata = fail
}

// SetMetadataBody serves body instead of the real metadata (nil restores it).
func (i *IdP) SetMetadataBody(body []byte) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.metadataBody = body
}

// SetNoRedirectBinding drops the HTTP-Redirect SSO endpoint from the
// metadata.
func (i *IdP) SetNoRedirectBinding(v bool) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.noRedirect = v
}

// Rotate switches the IdP to a new signing key; the metadata publishes the
// new certificate from now on.
func (i *IdP) Rotate(t *testing.T) {
	t.Helper()
	key, cert := NewKeyPair(t, i.now())
	i.mu.Lock()
	defer i.mu.Unlock()
	i.key, i.cert, i.published = key, cert, cert
}

// Certificate is the current signing certificate.
func (i *IdP) Certificate() *x509.Certificate {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.cert
}

// MetadataXML is the IdP's metadata document.
func (i *IdP) MetadataXML() string {
	i.mu.Lock()
	defer i.mu.Unlock()
	return string(i.metadataLocked())
}

func (i *IdP) metadataLocked() []byte {
	metaURL, _ := url.Parse(i.EntityID)
	ssoURL, _ := url.Parse(i.SSOURL)
	idp := &crewsaml.IdentityProvider{
		Key: i.key, Certificate: i.published, MetadataURL: *metaURL, SSOURL: *ssoURL,
		NameIDFormats: []crewsaml.NameIDFormat{crewsaml.PersistentNameIDFormat, crewsaml.EmailAddressNameIDFormat},
		Clock:         dsig.NewFakeClockAt(i.now()),
	}
	ed := idp.Metadata()
	if i.noRedirect {
		d := &ed.IDPSSODescriptors[0]
		var kept []crewsaml.Endpoint
		for _, e := range d.SingleSignOnServices {
			if e.Binding != crewsaml.HTTPRedirectBinding {
				kept = append(kept, e)
			}
		}
		d.SingleSignOnServices = kept
	}
	b, err := xml.MarshalIndent(ed, "", "  ")
	if err != nil {
		panic(err)
	}
	return b
}

func (i *IdP) serveMetadata(w http.ResponseWriter, r *http.Request) {
	i.mu.Lock()
	i.hits++
	fail, body := i.failMetadata, i.metadataBody
	if body == nil {
		body = i.metadataLocked()
	}
	i.mu.Unlock()
	if r.URL.Path != "/metadata" {
		http.NotFound(w, r)
		return
	}
	if fail {
		http.Error(w, "down", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/samlmetadata+xml")
	_, _ = w.Write(body)
}

// User is who the IdP says signed in.
type User struct {
	// NameID and its Format ("" = persistent; "-" = no NameID at all).
	NameID       string
	NameIDFormat string
	// Emails are the values of the "email" attribute (none = no attribute).
	Emails []string
	// Attributes are further attributes (Name -> values).
	Attributes map[string][]string
}

// Opts shapes one Response. The zero value signs the assertion only, with
// RSA-SHA256.
type Opts struct {
	// SignResponse signs the Response; NoAssertionSignature leaves the
	// assertion unsigned. Both false/true combinations are allowed, so
	// {NoAssertionSignature: true} is a fully unsigned response.
	SignResponse         bool
	NoAssertionSignature bool
	// SHA1 signs with rsa-sha1 / sha1 digests.
	SHA1 bool
	// SignKey and SignCert sign with another key pair (not in metadata).
	SignKey  *rsa.PrivateKey
	SignCert *x509.Certificate
	// Encrypt wraps the signed assertion in an EncryptedAssertion, for a
	// key the service provider does not have.
	Encrypt bool
	// Status replaces the Success status code.
	Status string
	// Assertion and Response edit the content before signing.
	Assertion func(a *crewsaml.Assertion)
	Response  func(r *crewsaml.Response)
	// Tamper edits the finished (signed) Response element.
	Tamper func(resp *etree.Element)
}

// AuthnRequest decodes the HTTP-Redirect AuthnRequest in authnURL and
// returns it with the RelayState.
func AuthnRequest(t *testing.T, authnURL string) (*crewsaml.AuthnRequest, string) {
	t.Helper()
	u, err := url.Parse(authnURL)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	deflated, err := base64.StdEncoding.DecodeString(q.Get("SAMLRequest"))
	if err != nil {
		t.Fatalf("SAMLRequest base64: %v", err)
	}
	raw, err := io.ReadAll(flate.NewReader(bytes.NewReader(deflated)))
	if err != nil {
		t.Fatalf("SAMLRequest inflate: %v", err)
	}
	var req crewsaml.AuthnRequest
	if err := xml.Unmarshal(raw, &req); err != nil {
		t.Fatalf("SAMLRequest xml: %v", err)
	}
	return &req, q.Get("RelayState")
}

// Respond answers the AuthnRequest in authnURL (the gateway's redirect to
// the IdP) for user u, and returns the base64 SAMLResponse and the
// RelayState to post to the ACS.
func (i *IdP) Respond(t *testing.T, authnURL string, u User, o Opts) (samlResponse, relayState string) {
	t.Helper()
	req, relay := AuthnRequest(t, authnURL)
	return i.RespondTo(t, req, u, o), relay
}

// RespondTo is Respond for an already decoded AuthnRequest.
func (i *IdP) RespondTo(t *testing.T, req *crewsaml.AuthnRequest, u User, o Opts) string {
	t.Helper()
	el := i.ResponseElement(t, req, u, o)
	doc := etree.NewDocument()
	doc.SetRoot(el)
	b, err := doc.WriteToBytes()
	if err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(b)
}

// ResponseElement builds the (signed) Response element.
func (i *IdP) ResponseElement(t *testing.T, req *crewsaml.AuthnRequest, u User, o Opts) *etree.Element {
	t.Helper()
	i.mu.Lock()
	key, cert := i.key, i.cert
	i.mu.Unlock()
	if o.SignKey != nil {
		key, cert = o.SignKey, o.SignCert
	}
	now := i.now().UTC()
	acs := req.AssertionConsumerServiceURL
	audience := ""
	if req.Issuer != nil {
		audience = req.Issuer.Value
	}

	a := &crewsaml.Assertion{
		ID: randomID(), IssueInstant: now, Version: "2.0",
		Issuer: crewsaml.Issuer{Format: "urn:oasis:names:tc:SAML:2.0:nameid-format:entity", Value: i.EntityID},
		Subject: &crewsaml.Subject{
			SubjectConfirmations: []crewsaml.SubjectConfirmation{{
				Method: "urn:oasis:names:tc:SAML:2.0:cm:bearer",
				SubjectConfirmationData: &crewsaml.SubjectConfirmationData{
					InResponseTo: req.ID, NotOnOrAfter: now.Add(5 * time.Minute), Recipient: acs,
				},
			}},
		},
		Conditions: &crewsaml.Conditions{
			NotBefore: now.Add(-30 * time.Second), NotOnOrAfter: now.Add(5 * time.Minute),
			AudienceRestrictions: []crewsaml.AudienceRestriction{{Audience: crewsaml.Audience{Value: audience}}},
		},
		AuthnStatements: []crewsaml.AuthnStatement{{
			AuthnInstant: now, SessionIndex: randomID(),
			AuthnContext: crewsaml.AuthnContext{AuthnContextClassRef: &crewsaml.AuthnContextClassRef{
				Value: "urn:oasis:names:tc:SAML:2.0:ac:classes:PasswordProtectedTransport"}},
		}},
	}
	if u.NameID != "-" {
		format := u.NameIDFormat
		if format == "" {
			format = string(crewsaml.PersistentNameIDFormat)
		}
		a.Subject.NameID = &crewsaml.NameID{Format: format, Value: u.NameID}
	}
	var attrs []crewsaml.Attribute
	if len(u.Emails) > 0 {
		attrs = append(attrs, attribute("email", u.Emails))
	}
	for name, vals := range u.Attributes {
		attrs = append(attrs, attribute(name, vals))
	}
	if len(attrs) > 0 {
		a.AttributeStatements = []crewsaml.AttributeStatement{{Attributes: attrs}}
	}
	if o.Assertion != nil {
		o.Assertion(a)
	}

	assertionEl := a.Element()
	if !o.NoAssertionSignature {
		signed, err := signingContext(t, key, cert, o.SHA1).SignEnveloped(assertionEl)
		if err != nil {
			t.Fatal(err)
		}
		a.Signature = signed.ChildElements()[len(signed.ChildElements())-1]
		assertionEl = a.Element()
	}
	if o.Encrypt {
		assertionEl = encrypt(t, assertionEl)
	}

	status := string(crewsaml.StatusSuccess)
	if o.Status != "" {
		status = o.Status
	}
	resp := &crewsaml.Response{
		Destination: acs, ID: randomID(), InResponseTo: req.ID, IssueInstant: now, Version: "2.0",
		Issuer: &crewsaml.Issuer{Format: "urn:oasis:names:tc:SAML:2.0:nameid-format:entity", Value: i.EntityID},
		Status: crewsaml.Status{StatusCode: crewsaml.StatusCode{Value: status}},
	}
	if o.Response != nil {
		o.Response(resp)
	}
	respEl := resp.Element()
	respEl.AddChild(assertionEl)
	if o.SignResponse {
		signed, err := signingContext(t, key, cert, o.SHA1).SignEnveloped(respEl)
		if err != nil {
			t.Fatal(err)
		}
		resp.Signature = signed.ChildElements()[len(signed.ChildElements())-1]
		respEl = resp.Element()
		respEl.AddChild(assertionEl)
	}
	if o.Tamper != nil {
		o.Tamper(respEl)
	}
	return respEl
}

func attribute(name string, vals []string) crewsaml.Attribute {
	at := crewsaml.Attribute{Name: name, NameFormat: "urn:oasis:names:tc:SAML:2.0:attrname-format:basic"}
	for _, v := range vals {
		at.Values = append(at.Values, crewsaml.AttributeValue{Type: "xs:string", Value: v})
	}
	return at
}

func signingContext(t *testing.T, key *rsa.PrivateKey, cert *x509.Certificate, sha1 bool) *dsig.SigningContext {
	t.Helper()
	ctx, err := dsig.NewSigningContext(key, [][]byte{cert.Raw})
	if err != nil {
		t.Fatal(err)
	}
	ctx.Canonicalizer = dsig.MakeC14N10ExclusiveCanonicalizerWithPrefixList("")
	method := dsig.RSASHA256SignatureMethod
	if sha1 {
		method = dsig.RSASHA1SignatureMethod
	}
	if err := ctx.SetSignatureMethod(method); err != nil {
		t.Fatal(err)
	}
	return ctx
}

// encrypt wraps el in an EncryptedAssertion for a throwaway key: a real
// XML encryption the service provider (which has no key) cannot undo.
func encrypt(t *testing.T, el *etree.Element) *etree.Element {
	t.Helper()
	_, cert := NewKeyPair(t, time.Now())
	doc := etree.NewDocument()
	doc.SetRoot(el.Copy())
	plain, err := doc.WriteToBytes()
	if err != nil {
		t.Fatal(err)
	}
	enc := xmlenc.OAEP()
	enc.BlockCipher = xmlenc.AES256GCM
	data, err := enc.Encrypt(cert, plain, nil)
	if err != nil {
		t.Fatal(err)
	}
	data.CreateAttr("Type", "http://www.w3.org/2001/04/xmlenc#Element")
	out := etree.NewElement("saml:EncryptedAssertion")
	out.CreateAttr("xmlns:saml", "urn:oasis:names:tc:SAML:2.0:assertion")
	out.AddChild(data)
	return out
}

func randomID() string {
	b := make([]byte, 20)
	_, _ = rand.Read(b)
	return fmt.Sprintf("id-%x", b)
}
