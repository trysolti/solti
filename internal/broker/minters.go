// Host-IAM per-run credential minters (§7.6 table, decision B-3
// host-attached identity): AWS STS AssumeRole with session tags and GCP
// IAM Credentials generateAccessToken. Both speak the services' HTTP
// APIs directly (no heavyweight SDK dependency); they sit behind tiny
// interfaces (AWSMinter / GCPMinter) so tests inject fakes and NEVER
// hit a live cloud.

package broker

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"time"

	"golang.org/x/oauth2/google"
)

// xmlnsRe strips default-namespace attributes. Real STS/GCP responses
// carry xmlns="…" (the fakes don't), and encoding/xml field paths do
// not match namespaced elements unless the struct knows the URI — so
// parse against a namespace-free copy instead.
var xmlnsRe = regexp.MustCompile(`\s+xmlns="[^"]*"`)

func stripXMLNS(b []byte) []byte { return xmlnsRe.ReplaceAll(b, nil) }

// AssumeRoleRequest is one per-run STS assumption.
type AssumeRoleRequest struct {
	RoleARN       string
	SessionID     string
	CronSessionID string
	// Tags are the STS session tags; the broker always includes
	// solti:session_id (and solti:cron_session_id for cron runs) so
	// tag-conditioned IAM policies can scope per session (§7.6).
	Tags     map[string]string
	Duration time.Duration
}

// AWSCreds is the minted STS credential set.
type AWSCreds struct {
	AccessKeyID     string
	SecretAccessKey string
	SessionToken    string
	Expiration      time.Time
}

// AWSMinter mints one per-run AWS credential.
type AWSMinter interface {
	AssumeRole(ctx context.Context, req AssumeRoleRequest) (AWSCreds, error)
}

// AccessTokenRequest is one per-run GCP access-token mint.
type AccessTokenRequest struct {
	ServiceAccount string // email
	Scopes         []string
	Lifetime       time.Duration
}

// GCPAccessToken is the minted OAuth access token.
type GCPAccessToken struct {
	Token  string
	Expiry time.Time
}

// GCPMinter mints one per-run GCP access token.
type GCPMinter interface {
	GenerateAccessToken(ctx context.Context, req AccessTokenRequest) (GCPAccessToken, error)
}

// AWSHostCredentials carries the control plane's own (host-attached,
// B-3) AWS identity — from the standard env contract (IRSA injects
// exactly these). Zero SecretAccessKey = not configured.
type AWSHostCredentials struct {
	AccessKeyID     string
	SecretAccessKey string
	SessionToken    string
	Region          string
}

// STSMinter is the real AWSMinter over the STS query protocol (SigV4).
type STSMinter struct {
	// Endpoint overrides the STS endpoint (tests point it at an
	// httptest server); empty = https://sts.{region}.amazonaws.com.
	Endpoint string
	// Creds is the host-attached identity assuming the role.
	Creds AWSHostCredentials
	// HTTP is optional (default: shared client).
	HTTP *http.Client
	// Now overrides signing time (tests).
	Now func() time.Time
}

// AssumeRole implements AWSMinter (Action=AssumeRole, session tags
// Tags.member.N, SigV4-signed with the host identity).
func (m *STSMinter) AssumeRole(ctx context.Context, req AssumeRoleRequest) (AWSCreds, error) {
	if m.Creds.SecretAccessKey == "" || m.Creds.AccessKeyID == "" {
		return AWSCreds{}, fmt.Errorf("broker: no host AWS identity configured (AWS_ACCESS_KEY_ID/AWS_SECRET_ACCESS_KEY)")
	}
	region := m.Creds.Region
	if region == "" {
		region = "us-east-1"
	}
	endpoint := m.Endpoint
	if endpoint == "" {
		endpoint = "https://sts." + region + ".amazonaws.com/"
	}
	form := url.Values{}
	form.Set("Action", "AssumeRole")
	form.Set("Version", "2011-06-15")
	form.Set("RoleArn", req.RoleARN)
	form.Set("RoleSessionName", "solti-"+req.SessionID)
	form.Set("DurationSeconds", fmt.Sprintf("%d", int(req.Duration.Seconds())))
	// Order matters for SigV4 canonicalization only via sorted query
	// encoding; member indexes must be 1-based and dense.
	members := make([]string, 0, len(req.Tags))
	for key := range req.Tags {
		members = append(members, key)
	}
	sort.Strings(members)
	for i, key := range members {
		prefix := fmt.Sprintf("Tags.member.%d.", i+1)
		form.Set(prefix+"Key", key)
		form.Set(prefix+"Value", req.Tags[key])
	}
	body := []byte(form.Encode())
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return AWSCreds{}, err
	}
	// The STS query protocol's form encoding (what AWS SDKs send).
	httpReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	now := m.Now
	if now == nil {
		now = time.Now
	}
	if err := signAWS(httpReq, m.Creds, region, "sts", body, now()); err != nil {
		return AWSCreds{}, err
	}
	resp, err := httpClient(m.HTTP).Do(httpReq)
	if err != nil {
		return AWSCreds{}, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return AWSCreds{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return AWSCreds{}, fmt.Errorf("broker: sts assume role: status %d", resp.StatusCode)
	}
	var out struct {
		// Flattened path on purpose: encoding/xml fills a field inside a
		// consumed parent struct with a chained path only if the wire
		// nests that path twice — real STS does not (found by the live
		// STS leg, G-BROKER).
		Credentials struct {
			AccessKeyID     string `xml:"AccessKeyId"`
			SecretAccessKey string `xml:"SecretAccessKey"`
			SessionToken    string `xml:"SessionToken"`
			Expiration      string `xml:"Expiration"`
		} `xml:"AssumeRoleResult>Credentials"`
	}
	if err := xml.Unmarshal(stripXMLNS(raw), &out); err != nil {
		return AWSCreds{}, fmt.Errorf("broker: sts response: %w", err)
	}
	c := out.Credentials
	if c.AccessKeyID == "" {
		return AWSCreds{}, fmt.Errorf("broker: sts response carried no credentials")
	}
	expiration, _ := time.Parse(time.RFC3339, c.Expiration)
	return AWSCreds{
		AccessKeyID:     c.AccessKeyID,
		SecretAccessKey: c.SecretAccessKey,
		SessionToken:    c.SessionToken,
		Expiration:      expiration,
	}, nil
}

// GCPMinterDefaults are the production endpoints.
const (
	gcpIAMCredentialsEndpoint = "https://iamcredentials.googleapis.com/v1/projects/-/serviceAccounts/"
)

// GCPTokenMinter is the real GCPMinter over the IAM Credentials REST
// API; the bearer token comes from the host-attached identity (GCE
// metadata server via x/oauth2/google — decision B-3).
type GCPTokenMinter struct {
	// Endpoint overrides the API root (tests point it at an httptest
	// server); empty = the production iamcredentials endpoint.
	Endpoint string
	// TokenSource yields the host identity's OAuth bearer token. nil =
	// google.DefaultTokenSource (metadata server on GCP hosts).
	TokenSource func(ctx context.Context, scopes []string) (string, error)
	// HTTP is optional (default: shared client).
	HTTP *http.Client
}

// GenerateAccessToken implements GCPMinter (lifetime seconds string,
// scopes list; the API caps lifetime at 12h — clamped by the broker).
func (m *GCPTokenMinter) GenerateAccessToken(ctx context.Context, req AccessTokenRequest) (GCPAccessToken, error) {
	endpoint := m.Endpoint
	if endpoint == "" {
		endpoint = gcpIAMCredentialsEndpoint
	}
	token, err := m.bearer(ctx, req.Scopes)
	if err != nil {
		return GCPAccessToken{}, err
	}
	body, err := json.Marshal(map[string]any{
		"scope":    req.Scopes,
		"lifetime": fmt.Sprintf("%ds", int(req.Lifetime.Seconds())),
	})
	if err != nil {
		return GCPAccessToken{}, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost,
		endpoint+req.ServiceAccount+":generateAccessToken", bytes.NewReader(body))
	if err != nil {
		return GCPAccessToken{}, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+token)
	resp, err := httpClient(m.HTTP).Do(httpReq)
	if err != nil {
		return GCPAccessToken{}, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return GCPAccessToken{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return GCPAccessToken{}, fmt.Errorf("broker: generateAccessToken: status %d", resp.StatusCode)
	}
	var out struct {
		AccessToken string `json:"accessToken"`
		ExpireTime  string `json:"expireTime"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return GCPAccessToken{}, fmt.Errorf("broker: generateAccessToken response: %w", err)
	}
	if out.AccessToken == "" {
		return GCPAccessToken{}, fmt.Errorf("broker: generateAccessToken response carried no token")
	}
	expiry, _ := time.Parse(time.RFC3339, out.ExpireTime)
	return GCPAccessToken{Token: out.AccessToken, Expiry: expiry}, nil
}

func (m *GCPTokenMinter) bearer(ctx context.Context, scopes []string) (string, error) {
	if m.TokenSource != nil {
		return m.TokenSource(ctx, scopes)
	}
	// Host-attached GCP identity: the metadata server issues scoped
	// tokens to pods/VMs running on the deployment's project (B-3).
	src := google.ComputeTokenSource("", scopes...)
	tok, err := src.Token()
	if err != nil {
		return "", fmt.Errorf("broker: gcp host token: %w", err)
	}
	return tok.AccessToken, nil
}

func httpClient(c *http.Client) *http.Client {
	if c != nil {
		return c
	}
	return http.DefaultClient
}
