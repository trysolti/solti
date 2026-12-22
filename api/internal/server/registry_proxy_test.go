package server

// Builtin-registry pull proxy (§3.4): credential enforcement + path
// forwarding to the internal registry:2.

import (
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRegistryProxyRejectsMissingAndWrongCreds(t *testing.T) {
	rp, err := NewRegistryProxy("http://registry-internal:5000", "solti-pull", "secret")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(rp.Handler())
	defer srv.Close()

	cases := []struct {
		name string
		hdr  map[string][]string
		want int
	}{
		{"no auth", nil, http.StatusUnauthorized},
		{"wrong user", map[string][]string{"Authorization": {basic("nope", "secret")}}, http.StatusUnauthorized},
		{"wrong pass", map[string][]string{"Authorization": {basic("solti-pull", "nope")}}, http.StatusUnauthorized},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req, _ := http.NewRequest(http.MethodGet, srv.URL+"/v2/", nil)
			for k, v := range tc.hdr {
				req.Header[k] = v
			}
			res, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			if res.StatusCode != tc.want {
				t.Fatalf("status = %d, want %d", res.StatusCode, tc.want)
			}
			if res.Header.Get("WWW-Authenticate") == "" {
				t.Fatal("401 must carry WWW-Authenticate: Basic (docker login flow)")
			}
		})
	}
}

func TestRegistryProxyForwardsWithCredsAndStripsAuth(t *testing.T) {
	var gotPath, gotAuth, gotHost string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotHost = r.Host
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("{}"))
	}))
	defer upstream.Close()

	rp, err := NewRegistryProxy(upstream.URL, "solti-pull", "secret")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(rp.Handler())
	defer srv.Close()

	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/v2/solti-registry/alpine/manifests/latest", nil)
	req.Header.Set("Authorization", basic("solti-pull", "secret"))
	req.Header.Set("Accept", "application/vnd.docker.distribution.manifest.v2+json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", res.StatusCode)
	}
	if gotPath != "/v2/solti-registry/alpine/manifests/latest" {
		t.Fatalf("path = %q", gotPath)
	}
	if gotAuth != "" {
		t.Fatalf("caller auth leaked upstream: %q", gotAuth)
	}
	if !strings.HasSuffix(gotHost, strings.TrimPrefix(strings.TrimPrefix(upstream.URL, "http://"), "https://")) {
		t.Fatalf("upstream host = %q", gotHost)
	}
}

func TestRegistryProxyRejectsBadTarget(t *testing.T) {
	if _, err := NewRegistryProxy("http://[::1", "u", "p"); err == nil {
		t.Fatal("unparseable target must fail")
	}
	if _, err := NewRegistryProxy("not-a-url", "u", "p"); err == nil {
		t.Fatal("hostless target must fail")
	}
}

func basic(user, pass string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+pass))
}
