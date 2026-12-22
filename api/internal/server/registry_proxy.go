package server

// Builtin registry:2 pull proxy (§3.4: "builtin = bundled registry:2
// exposed as oci; the API proxies blob pulls over its own domain so
// VMs need no registry-specific inbound config"). Docker/OCI clients
// hit /v2/... on the API's public host; the handler enforces the
// generated pull credentials (Basic auth, constant-time compare —
// these are the creds the §7.2 bundle carries) and reverse-proxies to
// the internal registry:2 (auth stripped; the internal registry is
// never exposed).

import (
	"crypto/subtle"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
)

// RegistryProxy pulls the /v2/ surface through to the internal
// registry:2. Zero-value (no target) = builtin registry not configured
// (the route is simply not registered).
type RegistryProxy struct {
	target   *httputil.ReverseProxy
	username string
	password string
}

// NewRegistryProxy builds the proxy toward targetURL (e.g.
// http://registry:5000). Returns an error when targetURL does not
// parse.
func NewRegistryProxy(targetURL, username, password string) (*RegistryProxy, error) {
	target, err := url.Parse(targetURL)
	if err != nil || target.Host == "" {
		return nil, errBadRegistryTarget(targetURL)
	}
	rp := &RegistryProxy{username: username, password: password}
	rp.target = httputil.NewSingleHostReverseProxy(target)
	// Preserve the request path as-is (registry:2 serves /v2/... too)
	// and never leak the caller's Authorization upstream (the internal
	// registry is unauthenticated by design; enforcement happens here).
	orig := rp.target.Director
	rp.target.Director = func(req *http.Request) {
		orig(req)
		req.Host = target.Host
		req.Header.Del("Authorization")
	}
	rp.target.ErrorHandler = func(w http.ResponseWriter, _ *http.Request, err error) {
		http.Error(w, "registry proxy: "+err.Error(), http.StatusBadGateway)
	}
	return rp, nil
}

func errBadRegistryTarget(u string) error {
	_, parseErr := url.Parse(u)
	return &url.Error{Op: "parse", URL: u, Err: parseErr}
}

// Handler enforces the pull credentials then proxies /v2/*.
func (rp *RegistryProxy) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !rp.allowed(r) {
			w.Header().Set("WWW-Authenticate", `Basic realm="solti-registry"`)
			http.Error(w, `{"error":"registry pull credentials required"}`, http.StatusUnauthorized)
			return
		}
		rp.target.ServeHTTP(w, r)
	})
}

// allowed constant-time verifies the Basic credentials.
func (rp *RegistryProxy) allowed(r *http.Request) bool {
	user, pass, ok := r.BasicAuth()
	if !ok {
		return false
	}
	userOK := subtle.ConstantTimeCompare([]byte(user), []byte(rp.username)) == 1
	passOK := subtle.ConstantTimeCompare([]byte(pass), []byte(rp.password)) == 1
	return userOK && passOK
}

// RegisterRoute mounts the /v2/ proxy on mux when rp is configured.
func (rp *RegistryProxy) RegisterRoute(mux *http.ServeMux) {
	if rp == nil {
		return
	}
	mux.Handle("/v2/", funcDenyNonV2(rp.Handler()))
}

// funcDenyNonV2 guards against path confusion (only /v2/ prefixes are
// proxied; the ServeMux already guarantees the prefix).
func funcDenyNonV2(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/v2/") {
			http.NotFound(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}
