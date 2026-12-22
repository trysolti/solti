// Package aws implements the §3.2–3.3 provider contracts for Amazon Web
// Services over the EC2 (Query protocol) / SSM / S3 REST APIs with
// AMBIENT credentials (solti-oss spec §3, decision B-3): instance
// profile or IRSA on hosts/clusters, the standard env vars and shared
// config files for operator runs. No stored cloud keys anywhere — the
// chain resolves what the host already has, in this order:
//
//  1. environment: AWS_ACCESS_KEY_ID + AWS_SECRET_ACCESS_KEY
//     (optional AWS_SESSION_TOKEN),
//  2. shared config: ~/.aws/credentials + ~/.aws/config for AWS_PROFILE
//     (or default),
//  3. IRSA: AWS_WEB_IDENTITY_TOKEN_FILE + AWS_ROLE_ARN → STS
//     AssumeRoleWithWebIdentity (the one unsigned call),
//  4. IMDSv2 instance profile on an EC2 host.
package aws

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Credentials are resolved AWS credentials (an instance profile / IRSA
// session carries a token; static operator keys do not).
type Credentials struct {
	AccessKeyID  string
	SecretKey    string
	SessionToken string // "" for static keys
	// Source documents the chain leg that produced them ("env",
	// "shared-config", "web-identity", "imds").
	Source string
	// Expiry is the session expiry for role credentials (zero = none).
	Expiry time.Time
}

// ErrNoCredentials marks an exhausted ambient chain (fail closed; never
// prompt).
var ErrNoCredentials = errors.New("aws: ambient credentials unavailable (env, shared config, IRSA or instance profile)")

// ResolveCredentials walks the ambient credential chain (§3 decision
// B-3). ctx bounds network legs (STS, IMDS).
func ResolveCredentials(ctx context.Context) (*Credentials, error) {
	if c := fromEnv(); c != nil {
		return c, nil
	}
	if c, err := fromSharedConfig(); err == nil && c != nil {
		return c, nil
	}
	if c, err := fromWebIdentity(ctx); err == nil && c != nil {
		return c, nil
	}
	if c, err := fromInstanceProfile(ctx); err == nil && c != nil {
		return c, nil
	}
	return nil, ErrNoCredentials
}

// fromEnv reads AWS_ACCESS_KEY_ID / AWS_SECRET_ACCESS_KEY
// (AWS_SESSION_TOKEN optional).
func fromEnv() *Credentials {
	id := os.Getenv("AWS_ACCESS_KEY_ID")
	secret := os.Getenv("AWS_SECRET_ACCESS_KEY")
	if id == "" || secret == "" {
		return nil
	}
	return &Credentials{AccessKeyID: id, SecretKey: secret, SessionToken: os.Getenv("AWS_SESSION_TOKEN"), Source: "env"}
}

// profileName resolves AWS_PROFILE or AWS_DEFAULT_PROFILE or "default".
func profileName() string {
	if p := os.Getenv("AWS_PROFILE"); p != "" {
		return p
	}
	if p := os.Getenv("AWS_DEFAULT_PROFILE"); p != "" {
		return p
	}
	return "default"
}

// sharedConfigPaths returns (credentialsPath, configPath).
func sharedConfigPaths() (string, string) {
	if dir := os.Getenv("AWS_SHARED_CREDENTIALS_FILE"); dir != "" {
		return dir, filepath.Join(filepath.Dir(dir), "config")
	}
	if dir := os.Getenv("AWS_CONFIG_FILE"); dir != "" {
		return filepath.Join(filepath.Dir(dir), "credentials"), dir
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", ""
	}
	return filepath.Join(home, ".aws", "credentials"), filepath.Join(home, ".aws", "config")
}

// iniSection finds the section for the profile in an AWS INI file.
// Config-file profiles carry the "profile " prefix ([profile solti]).
func iniSection(file, profile string) (map[string]string, bool) {
	fh, err := os.Open(file)
	if err != nil {
		return nil, false
	}
	defer fh.Close()
	want := "[" + profile + "]"
	wantConfig := "[profile " + profile + "]"
	current := ""
	out := map[string]string{}
	sc := bufio.NewScanner(fh)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			current = strings.ToLower(line)
			continue
		}
		if current != strings.ToLower(want) && current != strings.ToLower(wantConfig) {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		out[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
	}
	if len(out) == 0 {
		return nil, false
	}
	return out, true
}

// fromSharedConfig reads the named profile from ~/.aws/credentials
// (+ ~/.aws/config for session material).
func fromSharedConfig() (*Credentials, error) {
	credsFile, configFile := sharedConfigPaths()
	profile := profileName()
	if credsFile != "" {
		if sect, ok := iniSection(credsFile, profile); ok {
			c := &Credentials{
				AccessKeyID:  sect["aws_access_key_id"],
				SecretKey:    sect["aws_secret_access_key"],
				SessionToken: sect["aws_session_token"],
				Source:       "shared-config",
			}
			if c.AccessKeyID != "" && c.SecretKey != "" {
				return c, nil
			}
		}
	}
	_ = configFile
	return nil, ErrNoCredentials
}

// stsEndpoint is the STS host (overridable for contract tests).
var stsEndpoint = "https://sts.amazonaws.com"

// fromWebIdentity performs the IRSA exchange (AssumeRoleWithWebIdentity
// — unsigned, per the STS global-endpoint rules) when
// AWS_WEB_IDENTITY_TOKEN_FILE + AWS_ROLE_ARN are set.
func fromWebIdentity(ctx context.Context) (*Credentials, error) {
	tokenFile := os.Getenv("AWS_WEB_IDENTITY_TOKEN_FILE")
	roleArn := os.Getenv("AWS_ROLE_ARN")
	if tokenFile == "" || roleArn == "" {
		return nil, ErrNoCredentials
	}
	token, err := os.ReadFile(tokenFile)
	if err != nil {
		return nil, fmt.Errorf("aws: read web identity token: %w", err)
	}
	q := url.Values{}
	q.Set("Action", "AssumeRoleWithWebIdentity")
	q.Set("Version", "2011-06-15")
	q.Set("RoleArn", roleArn)
	if roleSession := os.Getenv("AWS_ROLE_SESSION_NAME"); roleSession != "" {
		q.Set("RoleSessionName", roleSession)
	} else {
		q.Set("RoleSessionName", "solti")
	}
	q.Set("WebIdentityToken", string(token))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, stsEndpoint, strings.NewReader(q.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: sts assume-role-with-web-identity: %v", ErrNoCredentials, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<10))
		return nil, fmt.Errorf("%w: sts status %d: %s", ErrNoCredentials, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var out struct {
		AssumeRoleWithWebIdentityResponse struct {
			AssumeRoleWithWebIdentityResult struct {
				Credentials struct {
					AccessKeyId     string `json:"AccessKeyId"`
					SecretAccessKey string `json:"SecretAccessKey"`
					SessionToken    string `json:"SessionToken"`
					Expiration      string `json:"Expiration"`
				} `json:"Credentials"`
			} `json:"AssumeRoleWithWebIdentityResult"`
		} `json:"AssumeRoleWithWebIdentityResponse"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil {
		return nil, fmt.Errorf("aws: decode sts response: %w", err)
	}
	c := out.AssumeRoleWithWebIdentityResponse.AssumeRoleWithWebIdentityResult.Credentials
	if c.AccessKeyId == "" || c.SecretAccessKey == "" {
		return nil, fmt.Errorf("%w: sts response missing credentials", ErrNoCredentials)
	}
	creds := &Credentials{AccessKeyID: c.AccessKeyId, SecretKey: c.SecretAccessKey, SessionToken: c.SessionToken, Source: "web-identity"}
	if c.Expiration != "" {
		if t, err := time.Parse(time.RFC3339, c.Expiration); err == nil {
			creds.Expiry = t
		}
	}
	return creds, nil
}

// imdsEndpoint is the IMDSv2 host (overridable for contract tests).
var imdsEndpoint = "http://169.254.169.254"

// imdsPut/Get fetch IMDSv2 values with the short-lived token.
func imdsPut(ctx context.Context, client *http.Client, path, ttl string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, imdsEndpoint+path, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("X-aws-ec2-metadata-token-ttl-seconds", ttl)
	return imdsDo(ctx, client, req)
}

func imdsGet(ctx context.Context, client *http.Client, path, token string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, imdsEndpoint+path, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("X-aws-ec2-metadata-token", token)
	return imdsDo(ctx, client, req)
}

func imdsDo(ctx context.Context, client *http.Client, req *http.Request) (string, error) {
	if client == nil {
		client = &http.Client{Timeout: 2 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("imds status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return "", err
	}
	return string(body), nil
}

// fromInstanceProfile resolves the EC2 instance-profile credentials via
// IMDSv2 (http://169.254.169.254 — non-routable link-local; the 1s
// client timeout keeps off-EC2 runs fast).
func fromInstanceProfile(ctx context.Context) (*Credentials, error) {
	client := &http.Client{Timeout: 2 * time.Second}
	tok, err := imdsPut(ctx, client, "/latest/api/token", "300")
	if err != nil {
		return nil, ErrNoCredentials
	}
	role, err := imdsGet(ctx, client, "/latest/meta-data/iam/security-credentials/", tok)
	if err != nil || strings.TrimSpace(role) == "" {
		return nil, ErrNoCredentials
	}
	role = strings.TrimSpace(strings.SplitN(role, "\n", 2)[0])
	body, err := imdsGet(ctx, client, "/latest/meta-data/iam/security-credentials/"+url.PathEscape(role), tok)
	if err != nil {
		return nil, ErrNoCredentials
	}
	var doc struct {
		AccessKeyID     string `json:"AccessKeyId"`
		SecretAccessKey string `json:"SecretAccessKey"`
		Token           string `json:"Token"`
		Expiration      string `json:"Expiration"`
	}
	if err := json.Unmarshal([]byte(body), &doc); err != nil {
		return nil, fmt.Errorf("aws: decode imds credentials: %w", err)
	}
	if doc.AccessKeyID == "" || doc.SecretAccessKey == "" {
		return nil, ErrNoCredentials
	}
	creds := &Credentials{AccessKeyID: doc.AccessKeyID, SecretKey: doc.SecretAccessKey, SessionToken: doc.Token, Source: "imds"}
	if doc.Expiration != "" {
		if t, err := time.Parse(time.RFC3339, doc.Expiration); err == nil {
			creds.Expiry = t
		}
	}
	return creds, nil
}
