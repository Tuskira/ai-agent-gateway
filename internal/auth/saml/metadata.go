package saml

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	crewsaml "github.com/crewjam/saml"
)

// metadata returns the IdP metadata. Inline or file metadata is fixed. URL
// metadata is fetched on first use and again once older than metadataTTL
// (or at once with force); concurrent callers
// share one fetch (singleflight) and the cache lock is never held across
// it. A failed fetch is retried no sooner than metadataRetry later;
// meanwhile previously fetched metadata, if any, stays in use.
func (p *Provider) metadata(now time.Time, force bool) (*crewsaml.EntityDescriptor, error) {
	p.mu.Lock()
	md, fetched, failed, static := p.md, p.fetchedAt, p.lastFail, p.static
	p.mu.Unlock()
	if static {
		return md, nil
	}
	if md != nil && !force && now.Sub(fetched) < metadataTTL {
		return md, nil
	}
	if !failed.IsZero() && now.Sub(failed) < metadataRetry {
		if md != nil {
			return md, nil
		}
		return nil, errors.New("IdP metadata fetch failed recently; retrying shortly")
	}

	got, err, _ := p.sf.Do("metadata", func() (any, error) { return p.fetchMetadata() })
	p.mu.Lock()
	defer p.mu.Unlock()
	if err != nil {
		p.lastFail = now
		if p.md != nil {
			return p.md, nil
		}
		return nil, err
	}
	p.md, p.fetchedAt, p.lastFail = got.(*crewsaml.EntityDescriptor), now, time.Time{}
	return p.md, nil
}

// metadataAge is how long ago URL metadata was fetched (0 for static).
func (p *Provider) metadataAge(now time.Time) (time.Duration, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.static || p.md == nil {
		return 0, false
	}
	return now.Sub(p.fetchedAt), true
}

func (p *Provider) fetchMetadata() (*crewsaml.EntityDescriptor, error) {
	// The fetch outlives any one request on purpose: callers share it.
	ctx, cancel := context.WithTimeout(context.Background(), httpTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.cfg.IdPMetadataURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/samlmetadata+xml, application/xml")
	resp, err := p.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch IdP metadata: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, fmt.Errorf("fetch IdP metadata: HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxMetadataBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read IdP metadata: %w", err)
	}
	if len(body) > maxMetadataBytes {
		return nil, errors.New("IdP metadata is larger than 1 MiB")
	}
	md, err := parseMetadata(body, p.cfg.IdPEntityID)
	if err != nil {
		return nil, fmt.Errorf("IdP metadata: %w", err)
	}
	return md, nil
}

// SPMetadata is the gateway's service provider metadata for this
// provider, for the IdP admin to import: the entity ID, every ACS URL
// with the HTTP-POST binding, the requested NameID format,
// WantAssertionsSigned, and no key (requests are unsigned and assertions
// cannot be encrypted to the gateway) and no single logout service (out
// of scope). It does not depend on the IdP's metadata.
func (p *Provider) SPMetadata() ([]byte, error) {
	sp := p.serviceProvider(nil, p.acs[0])
	ed := sp.Metadata()
	if len(ed.SPSSODescriptors) != 1 {
		return nil, errors.New("unexpected SP metadata shape")
	}
	d := &ed.SPSSODescriptors[0]
	d.SingleLogoutServices = nil
	d.KeyDescriptors = nil
	d.AssertionConsumerServices = make([]crewsaml.IndexedEndpoint, 0, len(p.acs))
	for i, u := range p.acs {
		isDefault := i == 0
		d.AssertionConsumerServices = append(d.AssertionConsumerServices, crewsaml.IndexedEndpoint{
			Binding: crewsaml.HTTPPostBinding, Location: u.String(), Index: i, IsDefault: &isDefault,
		})
	}
	out, err := xml.MarshalIndent(ed, "", "  ")
	if err != nil {
		return nil, err
	}
	return append([]byte(xml.Header), out...), nil
}
