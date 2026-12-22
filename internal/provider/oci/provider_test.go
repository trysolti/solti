package oci

import (
	"context"
	"testing"
	"time"
)

func newTestProvider(t *testing.T) *Provider {
	t.Helper()
	p, err := New("https://solti.example.com", "solti-pull", "generated-secret")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return p
}

func TestNewValidation(t *testing.T) {
	if _, err := New("", "u", "p"); err == nil {
		t.Fatal("missing public url must fail")
	}
	if _, err := New("https://x", "", "p"); err == nil {
		t.Fatal("missing username must fail")
	}
	if _, err := New("https://x", "u", ""); err == nil {
		t.Fatal("missing password must fail")
	}
}

func TestResolveNamesThroughAPIDomain(t *testing.T) {
	p := newTestProvider(t)
	ref, err := p.Resolve(context.Background(), "proj-1", "my-agent", "v3")
	if err != nil {
		t.Fatal(err)
	}
	// §3.4: pull through the API's own domain; docker hits /v2/…
	if ref != "https://solti.example.com/v2/solti-registry/my-agent:v3" {
		t.Fatalf("ref = %q", ref)
	}
}

func TestResolveNormalizesDockerHubRefs(t *testing.T) {
	p := newTestProvider(t)
	for _, image := range []string{"alpine", "docker.io/alpine", "docker.io/library/alpine", "index.docker.io/library/alpine", "https://index.docker.io/library/alpine"} {
		ref, err := p.Resolve(context.Background(), "", image, "latest")
		if err != nil {
			t.Fatalf("Resolve(%q): %v", image, err)
		}
		if ref != "https://solti.example.com/v2/solti-registry/alpine:latest" {
			t.Fatalf("Resolve(%q) = %q", image, ref)
		}
	}
	// Third-party hosts keep their path (registry:2 proxy caches any
	// upstream repo pulled through it).
	ref, err := p.Resolve(context.Background(), "", "ghcr.io/acme/agent", "1")
	if err != nil {
		t.Fatal(err)
	}
	if ref != "https://solti.example.com/v2/solti-registry/ghcr.io/acme/agent:1" {
		t.Fatalf("ref = %q", ref)
	}
}

func TestResolveRejectsDigestAndInlineTag(t *testing.T) {
	p := newTestProvider(t)
	if _, err := p.Resolve(context.Background(), "", "my-agent", "sha256:abc"); err == nil {
		t.Fatal("digest tag must be rejected")
	}
	if _, err := p.Resolve(context.Background(), "", "my-agent:latest", "v1"); err == nil {
		t.Fatal("inline tag in image must be rejected")
	}
	if _, err := p.Resolve(context.Background(), "", "", "v1"); err == nil {
		t.Fatal("empty image must be rejected")
	}
}

func TestPullCredentialsTTLAndRegistry(t *testing.T) {
	now := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
	p, err := New("https://solti.example.com", "solti-pull", "generated-secret")
	if err != nil {
		t.Fatal(err)
	}
	p.Now = func() time.Time { return now }
	creds, err := p.PullCredentials(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if creds.Username != "solti-pull" || creds.Password != "generated-secret" {
		t.Fatalf("creds = %+v", creds)
	}
	if creds.Registry != "solti.example.com" {
		t.Fatalf("registry host = %q", creds.Registry)
	}
	ttl := creds.ExpiresAt.Sub(now)
	if ttl <= 0 || ttl > 60*time.Minute {
		t.Fatalf("§3.4 pull-creds TTL = %v, want ≤60m", ttl)
	}
}
