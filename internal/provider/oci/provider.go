// Package oci implements the §3.4 RegistryProvider for the builtin
// registry:2 (Compose/Helm bundled, exposed as oci per §3.4): the API
// proxies blob pulls over its own domain (`/v2/…` behind the public
// URL) so VMs need no registry-specific inbound config, with generated
// bootstrap pull credentials delivered in the §7.2 bundle.
package oci

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/solti-oss/solti/internal/provider/registry"
)

// PullNamespace is the repo namespace under the API's /v2/ pull path.
const PullNamespace = "solti-registry"

// Provider is the builtin registry:2 RegistryProvider (§3.4).
type Provider struct {
	// PublicBaseURL is the API's public URL (§3.1 server.public_url);
	// VMs pull via {PublicBaseURL}/v2/{PullNamespace}/{repo}.
	PublicBaseURL string
	// Username / Password are the generated bootstrap pull creds
	// (compose `.env` / Helm secret); the API's /v2/ proxy enforces
	// them before forwarding to the internal registry:2.
	Username string
	Password string
	// Now is the clock seam (tests).
	Now func() time.Time
}

// New validates the config and builds the provider.
func New(publicBaseURL, username, password string) (*Provider, error) {
	if publicBaseURL == "" || username == "" || password == "" {
		return nil, fmt.Errorf("oci: public url, pull username and pull password are required")
	}
	return &Provider{
		PublicBaseURL: strings.TrimSuffix(publicBaseURL, "/"),
		Username:      username,
		Password:      password,
		Now:           time.Now,
	}, nil
}

// Name implements RegistryProvider (§3.4).
func (p *Provider) Name() string { return "oci" }

// Resolve implements RegistryProvider: fully-qualified image ref
// through the API's own domain (§3.4: "the API proxies blob pulls over
// its own domain"). Upstream normalization: docker.io / library
// prefixes are stripped so `alpine:latest`,
// `docker.io/library/alpine:latest` and `alpine:latest` all resolve to
// the same pull-through path.
func (p *Provider) Resolve(_ context.Context, _, image, tag string) (string, error) {
	repo := NormalizeRepo(image)
	if repo == "" || tag == "" {
		return "", fmt.Errorf("oci: image and tag are required")
	}
	if strings.Contains(tag, ":") || strings.ContainsAny(repo, ":@") {
		return "", fmt.Errorf("oci: image %q must be passed as separate repo+tag (no digest refs)", image)
	}
	return fmt.Sprintf("%s/v2/%s/%s:%s", p.PublicBaseURL, PullNamespace, repo, tag), nil
}

// NormalizeRepo strips docker.io hosts and the library/ namespace,
// lowercasing the ref (Docker repo rules). Third-party registry hosts
// are kept verbatim in the path.
func NormalizeRepo(image string) string {
	repo := strings.ToLower(strings.TrimSpace(image))
	repo = strings.TrimPrefix(repo, "https://")
	repo = strings.TrimPrefix(repo, "http://")
	repo = strings.TrimPrefix(repo, "index.docker.io/")
	repo = strings.TrimPrefix(repo, "docker.io/")
	repo = strings.TrimPrefix(repo, "library/")
	return strings.Trim(repo, "/")
}

// PullCredentials implements RegistryProvider: the generated bootstrap
// pull creds (§3.4: "generated bootstrap credentials"). Builtin creds
// are static per deployment (rotated by rotating the deployment
// secret); the presented TTL stays ≤60m per the §3.4 bundle contract.
// Documented interpretation — see the W4 report's ambiguity list.
func (p *Provider) PullCredentials(_ context.Context, _ string) (registry.RegistryCreds, error) {
	now := p.Now
	if p.Now == nil {
		now = time.Now
	}
	u, err := url.Parse(p.PublicBaseURL)
	if err != nil || u.Host == "" {
		return registry.RegistryCreds{}, fmt.Errorf("oci: invalid public base url %q", p.PublicBaseURL)
	}
	return registry.RegistryCreds{
		Username:  p.Username,
		Password:  p.Password,
		ExpiresAt: now().Add(registry.PullCredsTTL),
		Registry:  u.Host,
	}, nil
}
