package saml

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// The default metadata client must not follow an https IdP metadata URL
// onto plain http: a network attacker on that hop could swap the signing
// certificates and forge assertions for any user.
func TestMetadataClientRefusesHTTPSDowngrade(t *testing.T) {
	var plainHits atomic.Int32
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/hop" {
			http.Redirect(w, r, "/md", http.StatusFound)
			return
		}
		plainHits.Add(1)
		_, _ = w.Write([]byte("<EntityDescriptor/>"))
	}))
	defer plain.Close()
	var tlsSrv *httptest.Server
	tlsSrv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/to-http":
			http.Redirect(w, r, plain.URL+"/md", http.StatusFound)
		case "/to-https":
			http.Redirect(w, r, tlsSrv.URL+"/md", http.StatusFound)
		default:
			_, _ = w.Write([]byte("<EntityDescriptor/>"))
		}
	}))
	defer tlsSrv.Close()
	// The production client with only its transport swapped for one that
	// trusts the test server's certificate (CheckRedirect is the real one).
	c := metadataClient(tlsSrv.Client().Transport)

	resp, err := c.Get(tlsSrv.URL + "/to-http")
	if err == nil {
		resp.Body.Close()
		t.Fatal("https -> http redirect was followed")
	}
	if !strings.Contains(err.Error(), "non-https") {
		t.Errorf("err = %v", err)
	}
	if n := plainHits.Load(); n != 0 {
		t.Errorf("the plain-http metadata was fetched %d times", n)
	}

	for _, u := range []string{tlsSrv.URL + "/to-https", plain.URL + "/hop"} {
		resp, err := c.Get(u)
		if err != nil {
			t.Fatalf("%s: %v", u, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("%s: HTTP %d", u, resp.StatusCode)
		}
	}
}

func TestCheckMetadataRedirectRules(t *testing.T) {
	req := func(u string) *http.Request { r, _ := http.NewRequest(http.MethodGet, u, nil); return r }
	for _, tc := range []struct {
		from, to string
		ok       bool
	}{
		{"https://idp.example.com/md", "https://cdn.example.com/md", true},
		{"https://idp.example.com/md", "http://idp.example.com/md", false},
		{"https://idp.example.com/md", "ftp://idp.example.com/md", false},
		{"http://127.0.0.1:18443/md", "http://127.0.0.1:18443/other", true},
		{"http://127.0.0.1:18443/md", "https://idp.example.com/md", true},
		{"http://127.0.0.1:18443/md", "http://idp.example.com/md", false},
	} {
		err := checkMetadataRedirect(req(tc.to), []*http.Request{req(tc.from)})
		if (err == nil) != tc.ok {
			t.Errorf("%s -> %s: err = %v, want ok=%v", tc.from, tc.to, err, tc.ok)
		}
	}
}
