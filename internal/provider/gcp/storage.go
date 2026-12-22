package gcp

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"golang.org/x/oauth2/google"

	"github.com/solti-oss/solti/internal/provider/storage"
)

// Storage is the GCS StorageProvider (§3.3): Host-IAM credentials only
// (ADC) — never static user keys. Presigned URLs use GCS V4 signing; the
// signature comes from the ambient identity (embedded service-account
// key, or the IAM Credentials signBlob API when running as an attached
// service account without downloadable keys).
type Storage struct {
	ProjectID string
	// Prefix is the root prefix for workspaces (§3.1 storage.prefix).
	Prefix string
	HTTP   *http.Client
	base   string
	// signer is injectable for tests; nil resolves from ambient creds.
	signer requestSigner
}

// requestSigner signs short byte strings for V4 URL signing.
type requestSigner interface {
	identityEmail() string
	sign(ctx context.Context, payload []byte) ([]byte, error)
}

// NewStorage builds the GCS provider with ambient ADC.
func NewStorage(projectID, prefix string) (*Storage, error) {
	s := &Storage{ProjectID: projectID, Prefix: prefix, base: gcsBase}
	if err := s.ensureAuth(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Storage) ensureAuth() error {
	if s.HTTP != nil {
		if s.signer == nil {
			signer, err := ambientSigner(context.Background())
			if err != nil {
				return err
			}
			s.signer = signer
		}
		return nil
	}
	creds, err := google.FindDefaultCredentials(context.Background(), scopeCloudPlatform)
	if err != nil {
		return fmt.Errorf("gcs: ambient credentials (ADC) unavailable: %w", err)
	}
	if creds.TokenSource == nil {
		return fmt.Errorf("gcs: ambient credentials carry no token source")
	}
	s.HTTP = oauthClient(creds.TokenSource)
	signer, err := ambientSigner(context.Background())
	if err != nil {
		return err
	}
	s.signer = signer
	return nil
}

// Name implements StorageProvider.
func (s *Storage) Name() string { return "gcs" }

func (s *Storage) api() string {
	if s.base != "" {
		return s.base
	}
	return gcsBase
}

// gcsError renders a GCS JSON-API error.
func gcsError(op string, resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<10))
	var parsed struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	msg := strings.TrimSpace(string(body))
	if err := json.Unmarshal(body, &parsed); err == nil && parsed.Error.Message != "" {
		msg = parsed.Error.Message
	}
	return fmt.Errorf("%w: %s (HTTP %d): %s", storage.ErrProviderUnavailable, op, resp.StatusCode, msg)
}

// EnsureWorkspace resolves (creating the bucket if needed) the workspace
// root for a project (§3.3).
func (s *Storage) EnsureWorkspace(ctx context.Context, projectID string) (storage.Location, error) {
	if err := s.ensureAuth(); err != nil {
		return storage.Location{}, err
	}
	loc := storage.Location{Bucket: s.bucketName(projectID), Prefix: strings.Trim(s.Prefix+"/"+projectID, "/")}
	// Check-then-create; a 409 on create means it exists (fine).
	var meta map[string]any
	resp, err := s.do(ctx, http.MethodGet, fmt.Sprintf("/b/%s", url.PathEscape(loc.Bucket)), nil, &meta)
	if err != nil {
		return storage.Location{}, err
	}
	if resp.StatusCode == http.StatusOK {
		return loc, nil
	}
	if resp.StatusCode != http.StatusNotFound {
		return storage.Location{}, gcsError("get bucket "+loc.Bucket, resp)
	}
	createBody := map[string]any{"name": loc.Bucket}
	var created map[string]any
	resp, err = s.do(ctx, http.MethodPost, fmt.Sprintf("/b?project=%s", url.QueryEscape(s.ProjectID)), createBody, &created)
	if err != nil {
		return storage.Location{}, err
	}
	if resp.StatusCode == http.StatusConflict {
		return loc, nil // created concurrently — fine
	}
	if resp.StatusCode != http.StatusOK {
		return storage.Location{}, gcsError("create bucket "+loc.Bucket, resp)
	}
	return loc, nil
}

// bucketName derives a valid GCS bucket name from the host project.
func (s *Storage) bucketName(projectID string) string {
	name := "solti-workspaces-" + projectID
	return strings.ToLower(strings.NewReplacer("_", "-", ".", "-").Replace(name))
}

// PresignPut returns a V4-signed PUT URL for key under loc.
func (s *Storage) PresignPut(ctx context.Context, loc storage.Location, key string, ttl time.Duration) (string, error) {
	return s.presign(ctx, http.MethodPut, loc, key, ttl)
}

// PresignGet returns a V4-signed GET URL for key under loc.
func (s *Storage) PresignGet(ctx context.Context, loc storage.Location, key string, ttl time.Duration) (string, error) {
	return s.presign(ctx, http.MethodGet, loc, key, ttl)
}

// presign builds a GCS V4 signed URL over the JSON API path
// /storage/v1/b/{bucket}/o/{object}. Requires a signing-capable ambient
// identity (service account); authorized-user ADC cannot sign and
// returns storage.ErrPresignUnsupported.
func (s *Storage) presign(ctx context.Context, method string, loc storage.Location, key string, ttl time.Duration) (string, error) {
	if err := s.ensureAuth(); err != nil {
		return "", err
	}
	if s.signer == nil || s.signer.identityEmail() == "" {
		return "", storage.ErrPresignUnsupported
	}
	if ttl <= 0 || ttl > 12*time.Hour {
		ttl = storage.PresignTTL
	}
	now := time.Now().UTC()
	dateStamp := now.Format("20060102")
	timeStamp := now.Format("20060102T150405Z")
	credentialScope := dateStamp + "/auto/storage/goog4_request"
	email := s.signer.identityEmail()
	credential := email + "/" + credentialScope

	host := "storage.googleapis.com"
	canonicalURI := fmt.Sprintf("/storage/v1/b/%s/o/%s", loc.Bucket, escapeObjectPath(key))
	const signedHeaders = "host"
	canonicalQuery := map[string]string{
		"X-Goog-Algorithm":     "GOOG4-RSA-SHA256",
		"X-Goog-Credential":    credential,
		"X-Goog-Date":          timeStamp,
		"X-Goog-Expires":       fmt.Sprintf("%d", int(ttl.Seconds())),
		"X-Goog-SignedHeaders": signedHeaders,
	}
	// Canonical query string: keys sorted, RFC 3986 encoded.
	qKeys := make([]string, 0, len(canonicalQuery))
	for k := range canonicalQuery {
		qKeys = append(qKeys, k)
	}
	sort.Strings(qKeys)
	var qPairs []string
	for _, k := range qKeys {
		qPairs = append(qPairs, v4Encode(k)+"="+v4Encode(canonicalQuery[k]))
	}
	canonicalQueryString := strings.Join(qPairs, "&")

	canonicalRequest := strings.Join([]string{
		method,
		canonicalURI,
		canonicalQueryString,
		host + "\n" + signedHeaders,
		signedHeaders,
		"UNSIGNED-PAYLOAD",
	}, "\n")
	sum := sha256.Sum256([]byte(canonicalRequest))
	stringToSign := strings.Join([]string{
		"GOOG4-RSA-SHA256",
		timeStamp,
		credentialScope,
		hex.EncodeToString(sum[:]),
	}, "\n")

	sig, err := s.signer.sign(ctx, []byte(stringToSign))
	if err != nil {
		return "", fmt.Errorf("gcs: sign presigned url: %w", err)
	}
	qPairs = append(qPairs, "X-Goog-Signature="+hex.EncodeToString(sig))
	return "https://" + host + canonicalURI + "?" + strings.Join(qPairs, "&"), nil
}

// v4Encode RFC3986-encodes but keeps unreserved characters per the V4
// signing spec.
func v4Encode(s string) string {
	const unreserved = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_.~"
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if strings.IndexByte(unreserved, c) >= 0 {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

func escapeObjectPath(key string) string {
	// Object names in the canonical URI use path escaping, but the
	// canonical request needs RFC3986 encoding of "/" as well.
	return v4Encode(key)
}

// DeletePrefix removes every object under prefix (§3.3), paginating the
// list API.
func (s *Storage) DeletePrefix(ctx context.Context, loc storage.Location, prefix string) error {
	if err := s.ensureAuth(); err != nil {
		return err
	}
	prefix = strings.Trim(prefix, "/") + "/"
	pageToken := ""
	for {
		path := fmt.Sprintf("/b/%s/o?prefix=%s&maxResults=1000", url.PathEscape(loc.Bucket), url.QueryEscape(prefix))
		if pageToken != "" {
			path += "&pageToken=" + url.QueryEscape(pageToken)
		}
		var page struct {
			Items []struct {
				Name string `json:"name"`
			} `json:"items"`
			NextPageToken string `json:"nextPageToken"`
		}
		resp, err := s.do(ctx, http.MethodGet, path, nil, &page)
		if err != nil {
			return err
		}
		if resp.StatusCode != http.StatusOK {
			return gcsError("list objects "+loc.Bucket+"/"+prefix, resp)
		}
		for _, it := range page.Items {
			resp, err := s.do(ctx, http.MethodDelete, fmt.Sprintf("/b/%s/o/%s", url.PathEscape(loc.Bucket), v4Encode(it.Name)), nil, nil)
			if err != nil {
				return err
			}
			if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusOK {
				return gcsError("delete object "+it.Name, resp)
			}
		}
		if page.NextPageToken == "" {
			return nil
		}
		pageToken = page.NextPageToken
	}
}

// do is the GCS JSON-API request helper (mirrors Compute.do).
func (s *Storage) do(ctx context.Context, method, path string, body any, out any) (*http.Response, error) {
	var reader io.Reader
	if body != nil {
		buf, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("gcs: encode request: %w", err)
		}
		reader = bytes.NewReader(buf)
	}
	req, err := http.NewRequestWithContext(ctx, method, s.api()+path, reader)
	if err != nil {
		return nil, fmt.Errorf("gcs: build request: %w", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := s.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %s %s: %v", storage.ErrProviderUnavailable, method, path, err)
	}
	defer resp.Body.Close()
	if out != nil && resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(out); err != nil && !errors.Is(err, io.EOF) {
			return resp, fmt.Errorf("gcs: decode %s response: %w", path, err)
		}
	}
	return resp, nil
}

// --- signing identities ---

// ambientSigner resolves a requestSigner from the ambient ADC:
//   - service-account key file → local RSA-SHA256 signing
//   - attached service account (host VM/cluster metadata identity, no
//     key material) → IAM Credentials signBlob API
//   - authorized user (local `gcloud auth` credentials) → unsupported
func ambientSigner(ctx context.Context) (requestSigner, error) {
	creds, err := google.FindDefaultCredentials(ctx, scopeCloudPlatform)
	if err != nil {
		return nil, fmt.Errorf("gcs: ambient credentials (ADC) unavailable: %w", err)
	}
	var sa struct {
		Type        string `json:"type"`
		ClientEmail string `json:"client_email"`
		PrivateKey  string `json:"private_key"`
	}
	if len(creds.JSON) > 0 && json.Unmarshal(creds.JSON, &sa) == nil && sa.Type == "service_account" && sa.PrivateKey != "" {
		key, err := parseRSAKey(sa.PrivateKey)
		if err != nil {
			return nil, fmt.Errorf("gcs: parse service account key: %w", err)
		}
		return &keySigner{email: sa.ClientEmail, key: key}, nil
	}
	// Attached identity: resolve the service account email from the
	// metadata server (host VM / cluster); absent off-cloud.
	if email, err := metadataServiceAccountEmail(ctx); err == nil && email != "" {
		return &iamSigner{email: email}, nil
	}
	return nil, nil // authorized_user: signing unsupported (clear error at presign time)
}

// metadataServiceAccountEmail queries the GCE metadata server.
func metadataServiceAccountEmail(ctx context.Context) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		"http://metadata.google.internal/computeMetadata/v1/instance/service-accounts/default/email", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Metadata-Flavor", "Google")
	resp, err := (&http.Client{Timeout: 2 * time.Second}).Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 512))
	if err != nil || resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("metadata email: HTTP %d", resp.StatusCode)
	}
	return strings.TrimSpace(string(body)), nil
}

// parseRSAKey decodes a PEM PKCS#1 or PKCS#8 private key.
func parseRSAKey(pemKey string) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode([]byte(pemKey))
	if block == nil {
		return nil, fmt.Errorf("no PEM block")
	}
	if k, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return k, nil
	}
	k8, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	k, ok := k8.(*rsa.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("key is not RSA")
	}
	return k, nil
}

// keySigner signs locally with the service-account key from the
// credentials file.
type keySigner struct {
	email string
	key   *rsa.PrivateKey
}

func (k *keySigner) identityEmail() string { return k.email }

func (k *keySigner) sign(_ context.Context, payload []byte) ([]byte, error) {
	sum := sha256.Sum256(payload)
	return rsa.SignPKCS1v15(rand.Reader, k.key, crypto.SHA256, sum[:])
}

// iamSigner signs via the IAM Credentials signBlob API — the
// attached-identity path (no downloadable key material).
type iamSigner struct {
	email string
	HTTP  *http.Client
}

func (i *iamSigner) identityEmail() string { return i.email }

func (i *iamSigner) sign(ctx context.Context, payload []byte) ([]byte, error) {
	httpClient := i.HTTP
	if httpClient == nil {
		ts, err := ambientTokenSource(ctx)
		if err != nil {
			return nil, err
		}
		httpClient = oauthClient(ts)
	}
	body := map[string]string{
		"payload": base64.StdEncoding.EncodeToString(payload),
		"signAlg": "RSASSA_PKCS1_V1_5_SHA256",
	}
	buf, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		iamCredsBase+"/projects/-/serviceAccounts/"+i.email+":signBlob", bytes.NewReader(buf))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("iamcredentials signBlob: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		probe, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("iamcredentials signBlob: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(probe)))
	}
	var out struct {
		SignedBlob string `json:"signedBlob"` // base64
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return base64.StdEncoding.DecodeString(out.SignedBlob)
}
