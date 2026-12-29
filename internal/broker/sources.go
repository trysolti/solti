// External secret stores (§7.6 "External secret stores"): Vault, AWS
// Secrets Manager, GCP Secret Manager, Azure Key Vault. All four speak
// the store's HTTP API directly and share the SecretSource interface;
// they are read at dispatch for referenced names only and NEVER
// persisted. Tests inject fakes or point the clients at httptest
// servers — no live cloud calls.

package broker

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

// shared HTTP client (tests can point sources at httptest servers via
// config addr/endpoint overrides; no per-source transport tuning).
var sourceHTTP = &http.Client{}

// --- Vault (KV: v2 {data:{data:{value}}} and v1 {data:{value}}) ---

// VaultSource reads one secret per GET over the Vault HTTP API (token
// header auth; the token VALUE comes from the env var NAMED by
// config broker.sources.vault.token_env — never inline).
type VaultSource struct {
	// Addr is the Vault base URL, e.g. https://vault.example.com.
	Addr string
	// TokenEnv names the env var holding the Vault token.
	TokenEnv string
	// PathPrefix is the KV path above the secret name, e.g.
	// secret/data/solti (KV v2 mount).
	PathPrefix string
	// Getenv is overridable in tests (default os.Getenv).
	Getenv func(string) string
	// Client is overridable in tests.
	Client *http.Client
}

// Name implements SecretSource.
func (s *VaultSource) Name() string { return StoreVault }

// Get fetches one secret (KV v2 shape preferred, v1 fallback).
func (s *VaultSource) Get(ctx context.Context, name string) ([]byte, string, error) {
	if s.Addr == "" || s.PathPrefix == "" {
		return nil, "", fmt.Errorf("broker: vault source requires broker.sources.vault.addr and path_prefix")
	}
	getenv := s.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	token := getenv(s.TokenEnv)
	if s.TokenEnv == "" || token == "" {
		return nil, "", fmt.Errorf("broker: vault token env %q is not set", s.TokenEnv)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		strings.TrimRight(s.Addr, "/")+"/v1/"+strings.Trim(s.PathPrefix, "/")+"/"+name, nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("X-Vault-Token", token)
	resp, err := httpClient(s.Client).Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, "", err
	}
	if resp.StatusCode == http.StatusNotFound {
		return nil, "", ErrMissingSecret
	}
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("broker: vault get: status %d", resp.StatusCode)
	}
	var body struct {
		Data struct {
			Value    string         `json:"value"`
			Data     map[string]any `json:"data"`
			Metadata struct {
				Version int `json:"version"`
			} `json:"metadata"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil, "", fmt.Errorf("broker: vault response: %w", err)
	}
	// KV v2 nests the secret map under data.data; KV v1 puts it under
	// data directly.
	if v, ok := body.Data.Data["value"].(string); ok {
		return []byte(v), fmt.Sprintf("%d", body.Data.Metadata.Version), nil
	}
	if body.Data.Value != "" {
		return []byte(body.Data.Value), "", nil
	}
	return nil, "", fmt.Errorf("broker: vault response carries no value")
}

// --- AWS Secrets Manager ---

// AWSSMSource reads secrets via the Secrets Manager JSON API
// (GetSecretValue), SigV4-signed with the host identity.
type AWSSMSource struct {
	// Region is required (endpoint + signing scope).
	Region string
	// Endpoint overrides the service endpoint (tests).
	Endpoint string
	// Host yields the control plane identity; nil = standard AWS env
	// contract (IRSA / instance profile).
	Host func() AWSHostCredentials
	// Client is overridable in tests.
	Client *http.Client
	// Now overrides signing time (tests).
	Now func() time.Time
}

// Name implements SecretSource.
func (s *AWSSMSource) Name() string { return StoreAWSSM }

// Get fetches one secret (SecretString; SecretBinary fallback).
func (s *AWSSMSource) Get(ctx context.Context, name string) ([]byte, string, error) {
	if s.Region == "" {
		return nil, "", fmt.Errorf("broker: aws_sm source requires broker.sources.aws_sm.region")
	}
	creds := AWSHostCredentials{}
	if s.Host != nil {
		creds = s.Host()
	} else {
		creds = awsHostCredentialsFromEnv(os.Getenv, s.Region)
	}
	if creds.SecretAccessKey == "" {
		return nil, "", fmt.Errorf("broker: no host AWS identity configured (AWS_ACCESS_KEY_ID/AWS_SECRET_ACCESS_KEY)")
	}
	endpoint := s.Endpoint
	if endpoint == "" {
		endpoint = "https://secretsmanager." + s.Region + ".amazonaws.com/"
	}
	body, err := json.Marshal(map[string]string{"SecretId": name})
	if err != nil {
		return nil, "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("Content-Type", "application/x-amz-json-1.1")
	req.Header.Set("X-Amz-Target", "secretsmanager.GetSecretValue")
	now := s.Now
	if now == nil {
		now = time.Now
	}
	if err := signAWS(req, creds, s.Region, "secretsmanager", body, now()); err != nil {
		return nil, "", err
	}
	resp, err := httpClient(s.Client).Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, "", err
	}
	if resp.StatusCode == http.StatusNotFound || (resp.StatusCode == http.StatusBadRequest && contains(raw, "ResourceNotFoundException")) {
		return nil, "", ErrMissingSecret
	}
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("broker: aws_sm get: status %d", resp.StatusCode)
	}
	var out struct {
		SecretString string `json:"SecretString"`
		SecretBinary string `json:"SecretBinary"`
		VersionID    string `json:"VersionId"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, "", fmt.Errorf("broker: aws_sm response: %w", err)
	}
	if out.SecretString != "" {
		return []byte(out.SecretString), out.VersionID, nil
	}
	if out.SecretBinary != "" {
		decoded, err := base64.StdEncoding.DecodeString(out.SecretBinary)
		if err != nil {
			return nil, "", fmt.Errorf("broker: aws_sm SecretBinary: %w", err)
		}
		return decoded, out.VersionID, nil
	}
	return nil, "", fmt.Errorf("broker: aws_sm response carried no secret")
}

// --- GCP Secret Manager ---

// GCPSMSource reads secrets via the Secret Manager REST API
// (versions/latest:access), bearer-authenticated by the host-attached
// GCP identity (token_env override supported).
type GCPSMSource struct {
	// Project is the GCP project holding the secrets (required).
	Project string
	// Endpoint overrides the API root (tests).
	Endpoint string
	// TokenEnv names an env var whose value is used verbatim as the
	// bearer token; empty = host metadata identity.
	TokenEnv string
	// Token overrides TokenEnv directly (tests).
	Token string
	// Client is overridable in tests.
	Client *http.Client
}

// Name implements SecretSource.
func (s *GCPSMSource) Name() string { return StoreGCPSM }

// Get fetches one secret version (base64 payload.data decoded).
func (s *GCPSMSource) Get(ctx context.Context, name string) ([]byte, string, error) {
	if s.Project == "" {
		return nil, "", fmt.Errorf("broker: gcp_sm source requires broker.sources.gcp_sm.project")
	}
	token := s.Token
	if token == "" && s.TokenEnv != "" {
		token = os.Getenv(s.TokenEnv)
	}
	if token == "" {
		return nil, "", fmt.Errorf("broker: gcp_sm bearer token unavailable (token_env or host identity)")
	}
	endpoint := s.Endpoint
	if endpoint == "" {
		endpoint = "https://secretmanager.googleapis.com/v1/"
	}
	url := strings.TrimRight(endpoint, "/") + "/projects/" + s.Project +
		"/secrets/" + name + "/versions/latest:access"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := httpClient(s.Client).Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, "", err
	}
	if resp.StatusCode == http.StatusNotFound {
		return nil, "", ErrMissingSecret
	}
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("broker: gcp_sm get: status %d", resp.StatusCode)
	}
	var out struct {
		Name    string `json:"name"`
		Payload struct {
			Data string `json:"data"` // base64
		} `json:"payload"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, "", fmt.Errorf("broker: gcp_sm response: %w", err)
	}
	decoded, err := base64.StdEncoding.DecodeString(out.Payload.Data)
	if err != nil {
		return nil, "", fmt.Errorf("broker: gcp_sm payload: %w", err)
	}
	version := versionOfPath(out.Name)
	return decoded, version, nil
}

// --- Azure Key Vault ---

// AzureKVSource reads secrets via the Key Vault REST API. Auth is a
// bearer token from the env var NAMED by TokenEnv (AAD client-credential
// flows are deliberately out of scope for W13 — the §7.6 asymmetry the
// owner accepted extends to stores: no per-deployment AAD wiring).
type AzureKVSource struct {
	// VaultURL is the vault base URL, e.g. https://solti.vault.azure.net.
	VaultURL string
	// TokenEnv names the env var holding an access token scoped to
	// https://vault.azure.net/.default (required).
	TokenEnv string
	// Token overrides TokenEnv directly (tests).
	Token string
	// Client is overridable in tests.
	Client *http.Client
}

// Name implements SecretSource.
func (s *AzureKVSource) Name() string { return StoreAzureKV }

// Get fetches one secret version.
func (s *AzureKVSource) Get(ctx context.Context, name string) ([]byte, string, error) {
	if s.VaultURL == "" {
		return nil, "", fmt.Errorf("broker: azure_keyvault source requires broker.sources.azure_keyvault.vault_url")
	}
	token := s.Token
	if token == "" && s.TokenEnv != "" {
		token = os.Getenv(s.TokenEnv)
	}
	if token == "" {
		return nil, "", fmt.Errorf("broker: azure_keyvault token env %q is not set", s.TokenEnv)
	}
	url := strings.TrimRight(s.VaultURL, "/") + "/secrets/" + name + "?api-version=7.4"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := httpClient(s.Client).Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, "", err
	}
	if resp.StatusCode == http.StatusNotFound {
		return nil, "", ErrMissingSecret
	}
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("broker: azure_keyvault get: status %d", resp.StatusCode)
	}
	var out struct {
		Value      string `json:"value"`
		Attributes struct {
			Updated int64 `json:"updated"` // unix seconds
		} `json:"attributes"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, "", fmt.Errorf("broker: azure_keyvault response: %w", err)
	}
	version := ""
	if out.Attributes.Updated > 0 {
		version = fmt.Sprintf("%d", out.Attributes.Updated)
	}
	return []byte(out.Value), version, nil
}

// --- helpers ---

// versionOfPath extracts the trailing version id from a GCP SM version
// resource name (…/secrets/n/versions/3 → "3"); "latest" when absent.
func versionOfPath(name string) string {
	const marker = "/versions/"
	if idx := strings.LastIndex(name, marker); idx >= 0 {
		return name[idx+len(marker):]
	}
	return "latest"
}

// contains reports whether the JSON payload mentions the substring
// (used to map AWS SM "not found" error shapes).
func contains(raw []byte, substr string) bool {
	return strings.Contains(string(raw), substr)
}
