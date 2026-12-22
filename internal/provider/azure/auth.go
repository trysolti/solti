// Package azure implements the §3.2–3.3 provider contracts for
// Microsoft Azure over the Azure Resource Manager (ARM) / Blob REST
// APIs with AMBIENT credentials (solti-oss spec §3, decision B-3):
//
//   - Managed Identity via IMDS on Azure hosts (169.254.169.254),
//   - a service principal via the standard AZURE_TENANT_ID /
//     AZURE_CLIENT_ID / AZURE_CLIENT_SECRET env vars for operator runs
//     (client-credentials grant; the principal needs VM Contributor +
//     Network Contributor scoped to the deployment resources).
//
// No stored cloud keys anywhere. Workers receive no cloud identity
// (no MSI on the VM), no SSH (osProfile disables password auth and
// carries no public keys) — the §7.2 payload is the only credential
// channel and all VM→control-plane traffic is outbound-only.
package azure

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ARM / AAD endpoints (overridable for contract tests).
const (
	defaultARMBase   = "https://management.azure.com"
	defaultAADHost   = "https://login.microsoftonline.com"
	defaultIMDSEndpt = "http://169.254.169.254"
	armScope         = "https://management.azure.com/.default"
	// blobOAuthResource is the OAuth resource for data-plane blob calls
	// (user-delegation keys require an AAD token on the storage account).
	blobOAuthResource = "https://storage.azure.com/.default"
	// apiVersion is the Microsoft.Compute API version Solti speaks.
	apiVersion = "2024-03-01"
	// locationsAPIVersion is the subscription/locations version for the
	// availability-zone mappings (§3.5 zone shortlist).
	locationsAPIVersion = "2022-12-01"
)

// TokenProvider resolves AAD access tokens from the ambient identity.
type TokenProvider struct {
	// HTTPClient overrides the client (tests); nil = 15s default.
	HTTPClient *http.Client
	// aadHost/imds are the token endpoints (tests swap them).
	aadHost string
	imds    string
	// now is the clock seam (tests).
	now func() time.Time

	mu        sync.Mutex
	armCached *cachedToken
}

type cachedToken struct {
	value   string
	expires time.Time
}

// NewTokenProvider builds the ambient token provider.
func NewTokenProvider() *TokenProvider {
	return &TokenProvider{aadHost: defaultAADHost, imds: defaultIMDSEndpt, now: time.Now}
}

// ErrNoIdentity marks an exhausted ambient identity chain.
var ErrNoIdentity = errors.New("azure: ambient identity unavailable (AZURE_* service principal env vars or managed identity)")

// ARMToken returns a management-plane access token (cached until
// 5 minutes before expiry).
func (t *TokenProvider) ARMToken(ctx context.Context) (string, error) {
	return t.token(ctx, armScope)
}

// BlobToken returns a data-plane storage access token (user-delegation
// keys, container/blob management).
func (t *TokenProvider) BlobToken(ctx context.Context) (string, error) {
	return t.token(ctx, blobOAuthResource)
}

func (t *TokenProvider) token(ctx context.Context, scope string) (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.armCached != nil && t.now().Add(5*time.Minute).Before(t.armCached.expires) {
		return t.armCached.value, nil
	}
	tok, exp, err := t.fetch(ctx, scope)
	if err != nil {
		return "", err
	}
	t.armCached = &cachedToken{value: tok, expires: exp}
	return tok, nil
}

// fetch runs the SP client-credentials grant, falling back to the IMDS
// managed identity.
func (t *TokenProvider) fetch(ctx context.Context, scope string) (string, time.Time, error) {
	if tenant, client, secret := os.Getenv("AZURE_TENANT_ID"), os.Getenv("AZURE_CLIENT_ID"), os.Getenv("AZURE_CLIENT_SECRET"); tenant != "" && client != "" && secret != "" {
		tok, exp, err := t.clientCredentials(ctx, tenant, client, secret, scope)
		if err == nil {
			return tok, exp, nil
		}
		return "", time.Time{}, fmt.Errorf("azure: service-principal token: %w", err)
	}
	tok, exp, err := t.managedIdentity(ctx, scope)
	if err == nil {
		return tok, exp, nil
	}
	return "", time.Time{}, fmt.Errorf("%w: %v", ErrNoIdentity, err)
}

// clientCredentials performs the AAD OAuth2 client-credentials grant.
func (t *TokenProvider) clientCredentials(ctx context.Context, tenant, clientID, clientSecret, scope string) (string, time.Time, error) {
	form := url.Values{}
	form.Set("grant_type", "client_credentials")
	form.Set("client_id", clientID)
	form.Set("client_secret", clientSecret)
	form.Set("scope", scope)
	endpoint := t.aadHost + "/" + url.PathEscape(tenant) + "/oauth2/v2.0/token"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return "", time.Time{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	tok, exp, err := t.postToken(ctx, req)
	if err != nil {
		return "", time.Time{}, err
	}
	return tok, exp, nil
}

// managedIdentity requests a token from the IMDS managed-identity
// endpoint (link-local; a short client timeout keeps off-Azure runs
// fast).
func (t *TokenProvider) managedIdentity(ctx context.Context, resource string) (string, time.Time, error) {
	q := url.Values{}
	q.Set("api-version", "2018-02-01")
	q.Set("resource", strings.TrimSuffix(resource, "/.default"))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, t.imds+"/metadata/identity/oauth2/token?"+q.Encode(), nil)
	if err != nil {
		return "", time.Time{}, err
	}
	req.Header.Set("Metadata", "true")
	tok, exp, err := t.postToken(ctx, req)
	if err != nil {
		return "", time.Time{}, err
	}
	return tok, exp, nil
}

// postToken decodes an OAuth token response ({access_token, expires_in,
// expires_on}).
func (t *TokenProvider) postToken(ctx context.Context, req *http.Request) (string, time.Time, error) {
	client := t.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", time.Time{}, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", time.Time{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return "", time.Time{}, fmt.Errorf("token endpoint status %d: %s", resp.StatusCode, truncateForMsg(body))
	}
	var out struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"` // seconds (AAD v2)
		ExpiresOn   string `json:"expires_on"` // unix epoch (IMDS)
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return "", time.Time{}, fmt.Errorf("decode token response: %w", err)
	}
	if out.AccessToken == "" {
		return "", time.Time{}, errors.New("token response missing access_token")
	}
	now := t.now
	if now == nil {
		now = time.Now
	}
	exp := now().Add(time.Duration(out.ExpiresIn) * time.Second)
	if out.ExpiresIn == 0 && out.ExpiresOn != "" {
		if sec, err := strconv.ParseInt(out.ExpiresOn, 10, 64); err == nil {
			exp = time.Unix(sec, 0)
		}
	}
	return out.AccessToken, exp, nil
}

func truncateForMsg(b []byte) string {
	const max = 512
	if len(b) > max {
		return string(b[:max])
	}
	return string(b)
}
