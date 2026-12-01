package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func validSAMLProvider() SAMLProvider {
	return SAMLProvider{
		Name: "okta", IdPMetadataURL: "https://acme.okta.com/app/exk1/sso/saml/metadata",
		ACSURL: "https://console.example.com/api/v1/auth/saml/okta/acs",
		Tenant: "default", AllowedEmailDomains: []string{"example.com"},
	}
}

func TestSAMLValidate(t *testing.T) {
	cases := []struct {
		name string
		edit func(p *SAMLProvider)
		want string // "" = valid
	}{
		{"valid", func(*SAMLProvider) {}, ""},
		{"inline metadata", func(p *SAMLProvider) { p.IdPMetadataURL, p.IdPMetadataXML = "", "<EntityDescriptor/>" }, ""},
		{"metadata file", func(p *SAMLProvider) { p.IdPMetadataURL, p.IdPMetadataFile = "", "/etc/gw/idp.xml" }, ""},
		{"loopback http metadata and acs", func(p *SAMLProvider) {
			p.IdPMetadataURL = "http://localhost:18180/realms/x/protocol/saml/descriptor"
			p.ACSURL = "http://127.0.0.1:18081/api/v1/auth/saml/okta/acs"
		}, ""},
		{"extra acs urls", func(p *SAMLProvider) {
			p.ACSURLs = []string{"https://other.example.com/api/v1/auth/saml/okta/acs"}
		}, ""},
		{"urn entity ids", func(p *SAMLProvider) { p.SPEntityID = "urn:example:gateway"; p.IdPEntityID = "urn:idp" }, ""},
		{"uri attributes", func(p *SAMLProvider) {
			p.EmailAttribute = "http://schemas.xmlsoap.org/ws/2005/05/identity/claims/emailaddress"
			p.NameAttribute = "http://schemas.xmlsoap.org/ws/2005/05/identity/claims/name#x"
			p.SubjectAttribute = "urn:oid:0.9.2342.19200300.100.1.1"
		}, ""},
		{"name id formats", func(p *SAMLProvider) { p.NameIDFormat = "email" }, ""},
		{"jit admin", func(p *SAMLProvider) { p.Provision = "jit"; p.JITRole = "admin" }, ""},
		{"bad name", func(p *SAMLProvider) { p.Name = "Okta SSO" }, "name"},
		{"long display name", func(p *SAMLProvider) { p.DisplayName = strings.Repeat("x", 65) }, "display_name"},
		{"no metadata", func(p *SAMLProvider) { p.IdPMetadataURL = "" }, "exactly one of idp_metadata_url"},
		{"two metadata sources", func(p *SAMLProvider) { p.IdPMetadataXML = "<x/>" }, "exactly one of idp_metadata_url"},
		{"blank metadata xml", func(p *SAMLProvider) { p.IdPMetadataURL, p.IdPMetadataXML = "", "  " }, "exactly one of idp_metadata_url"},
		{"plain http metadata url", func(p *SAMLProvider) { p.IdPMetadataURL = "http://idp.example.com/md" }, "https"},
		{"entra metadata url with appid query", func(p *SAMLProvider) {
			p.IdPMetadataURL = "https://login.microsoftonline.com/tid/federationmetadata/2007-06/federationmetadata.xml?appid=abc"
		}, ""},
		{"metadata url with fragment", func(p *SAMLProvider) { p.IdPMetadataURL = "https://idp.example.com/md#x" }, "absolute URL"},
		{"metadata url with userinfo", func(p *SAMLProvider) { p.IdPMetadataURL = "https://u:p@idp.example.com/md" }, "absolute URL"},
		{"plain http metadata url with query", func(p *SAMLProvider) { p.IdPMetadataURL = "http://idp.example.com/md?x=1" }, "https"},
		{"huge metadata xml", func(p *SAMLProvider) {
			p.IdPMetadataURL, p.IdPMetadataXML = "", strings.Repeat("x", 1<<20+1)
		}, "1 MiB"},
		{"blank idp entity id", func(p *SAMLProvider) { p.IdPEntityID = "  " }, "idp_entity_id"},
		{"long idp entity id", func(p *SAMLProvider) { p.IdPEntityID = strings.Repeat("x", 1025) }, "idp_entity_id"},
		{"relative sp entity id", func(p *SAMLProvider) { p.SPEntityID = "gateway" }, "sp_entity_id"},
		{"sp entity id with space", func(p *SAMLProvider) { p.SPEntityID = "urn:a b" }, "sp_entity_id"},
		{"no acs", func(p *SAMLProvider) { p.ACSURL = "" }, "acs_url is required"},
		{"acs wrong path", func(p *SAMLProvider) { p.ACSURL = "https://console.example.com/acs" }, "path"},
		{"acs other provider path", func(p *SAMLProvider) {
			p.ACSURL = "https://console.example.com/api/v1/auth/saml/other/acs"
		}, "path"},
		{"acs plain http", func(p *SAMLProvider) {
			p.ACSURL = "http://console.example.com/api/v1/auth/saml/okta/acs"
		}, "https"},
		{"bad name id format", func(p *SAMLProvider) { p.NameIDFormat = "transient" }, "name_id_format"},
		{"bad email attribute", func(p *SAMLProvider) { p.EmailAttribute = "e mail" }, "email_attribute"},
		{"bad subject attribute", func(p *SAMLProvider) { p.SubjectAttribute = strings.Repeat("a", 257) }, "subject_attribute"},
		{"bad name attribute", func(p *SAMLProvider) { p.NameAttribute = "a<b" }, "name_attribute"},
		{"no tenant", func(p *SAMLProvider) { p.Tenant = " " }, "tenant"},
		{"no domains", func(p *SAMLProvider) { p.AllowedEmailDomains = nil }, "allowed_email_domains"},
		{"wildcard domain", func(p *SAMLProvider) { p.AllowedEmailDomains = []string{"*.example.com"} }, "allowed_email_domains"},
		{"bad provision", func(p *SAMLProvider) { p.Provision = "all" }, "provision"},
		{"jit_role without jit", func(p *SAMLProvider) { p.JITRole = "viewer" }, "jit_role"},
		{"jit platform-admin", func(p *SAMLProvider) { p.Provision = "jit"; p.JITRole = "platform-admin" }, "jit_role"},
		{"session_max above global", func(p *SAMLProvider) { p.SessionMax = 48 * time.Hour }, "session_max"},
		{"negative session_max", func(p *SAMLProvider) { p.SessionMax = -time.Second }, "session_max"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Default()
			p := validSAMLProvider()
			tc.edit(&p)
			cfg.Auth.SAML.Providers = []SAMLProvider{p}
			err := cfg.Validate()
			if tc.want == "" {
				if err != nil {
					t.Fatalf("Validate: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.HasPrefix(err.Error(), "auth.saml.providers[") {
				t.Fatalf("Validate error = %v, want one under auth.saml.providers mentioning %q", err, tc.want)
			}
		})
	}

	cfg := Default()
	cfg.Auth.SAML.Providers = []SAMLProvider{validSAMLProvider(), validSAMLProvider()}
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Errorf("duplicate names: Validate error = %v", err)
	}
}

func TestSSONamesUniqueAcrossProtocols(t *testing.T) {
	cfg := Default()
	o := validOIDCProvider()
	s := validSAMLProvider()
	s.Name = o.Name
	s.ACSURL = "https://console.example.com/api/v1/auth/saml/" + o.Name + "/acs"
	cfg.Auth.OIDC.Providers = []OIDCProvider{o}
	cfg.Auth.SAML.Providers = []SAMLProvider{s}
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "unique across both") {
		t.Errorf("same name in OIDC and SAML: Validate error = %v", err)
	}
	cfg.Auth.SAML.Providers = []SAMLProvider{validSAMLProvider()}
	if err := cfg.Validate(); err != nil {
		t.Errorf("distinct names: Validate = %v", err)
	}
}

func TestSAMLDefaults(t *testing.T) {
	p := validSAMLProvider()
	if p.EmailAttributeName() != "email" {
		t.Errorf("email_attribute default = %q, want email", p.EmailAttributeName())
	}
	if p.EffectiveNameIDFormat() != SAMLNameIDPersistent {
		t.Errorf("name_id_format default = %q, want persistent", p.EffectiveNameIDFormat())
	}
	if got, want := p.EffectiveSPEntityID(), "https://console.example.com/api/v1/auth/saml/okta/metadata"; got != want {
		t.Errorf("sp_entity_id default = %q, want %q", got, want)
	}
	p.SPEntityID = "urn:gw"
	if p.EffectiveSPEntityID() != "urn:gw" {
		t.Errorf("configured sp_entity_id not used: %q", p.EffectiveSPEntityID())
	}
	p.ACSURLs = []string{"https://b.example.com/api/v1/auth/saml/okta/acs"}
	if got := p.AllACSURLs(); len(got) != 2 || got[0] != p.ACSURL {
		t.Errorf("AllACSURLs = %v", got)
	}
}

func TestSAMLProvidersFromYAMLAndEnv(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "gw.yml")
	yml := `auth:
  saml:
    providers:
      - name: okta
        display_name: Okta
        idp_metadata_url: https://acme.okta.com/app/exk1/sso/saml/metadata
        acs_url: https://console.example.com/api/v1/auth/saml/okta/acs
        email_attribute: email
        tenant: default
        allowed_email_domains: [example.com]
        provision: jit
        jit_role: viewer
`
	if err := os.WriteFile(path, []byte(yml), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GATEWAY_MASTER_KEY", "x")
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load(yaml): %v", err)
	}
	ps := cfg.Auth.SAML.Providers
	if len(ps) != 1 || ps[0].Name != "okta" || ps[0].DisplayName != "Okta" || ps[0].Provision != "jit" {
		t.Fatalf("providers = %+v", ps)
	}

	t.Setenv("GATEWAY_AUTH_SAML_PROVIDERS", `[{"name":"entra","idp_metadata_url":"https://login.microsoftonline.com/t/federationmetadata/2007-06/federationmetadata.xml",
		"acs_urls":["https://console.example.com/api/v1/auth/saml/entra/acs"],
		"email_attribute":"http://schemas.xmlsoap.org/ws/2005/05/identity/claims/emailaddress",
		"tenant":"default","allowed_email_domains":["example.com"],"session_max":"8h"}]`)
	cfg, err = Load(path)
	if err != nil {
		t.Fatalf("Load(env): %v", err)
	}
	ps = cfg.Auth.SAML.Providers
	if len(ps) != 1 || ps[0].Name != "entra" || ps[0].SessionMax != 8*time.Hour || len(ps[0].ACSURLs) != 1 {
		t.Fatalf("env providers = %+v (the env value replaces the file's list)", ps)
	}

	t.Setenv("GATEWAY_AUTH_SAML_PROVIDERS", `[{"name":"x","bogus_key":1}]`)
	if _, err := Load(path); err == nil || !strings.Contains(err.Error(), "GATEWAY_AUTH_SAML_PROVIDERS") {
		t.Errorf("unknown key in env JSON: Load error = %v", err)
	}
	t.Setenv("GATEWAY_AUTH_SAML_PROVIDERS", `not json [`)
	if _, err := Load(path); err == nil {
		t.Error("malformed env JSON loaded")
	}
}

func TestUnknownEnvVarsKnowsSAMLProviders(t *testing.T) {
	t.Setenv("GATEWAY_AUTH_SAML_PROVIDERS", "[]")
	for _, name := range UnknownEnvVars(Default()) {
		if name == "GATEWAY_AUTH_SAML_PROVIDERS" {
			t.Errorf("%s reported as unknown", name)
		}
	}
}
