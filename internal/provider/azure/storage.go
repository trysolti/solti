// Azure Blob Storage StorageProvider (solti-oss spec §3.3 "azblob"):
// control-plane calls (container create, list, delete) authenticate
// with the ambient AAD token; the presigned URL contract (§3.3
// PresignPut/PresignGet) is honored with USER-DELEGATION SAS — the only
// presigning form that derives from the ambient identity (an account
// key would be a static stored key, which §3.3 forbids: "Host-IAM-
// derived credentials ... never static user keys").
//
// Consumers of a presigned PUT must send the Blob-specific header
// `x-ms-blob-type: BlockBlob` (documented at the §7.2 worker contract);
// presigned GETs carry no extra header requirement.
package azure

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/solti-oss/solti/internal/provider/compute"
	"github.com/solti-oss/solti/internal/provider/storage"
)

// SAS signing version (matches the string-to-sign field set below).
const (
	sasAPIVersion = "2023-11-03"
	// sasLifetime bounds a SAS (and its delegation key window).
	sasLifetime = 6 * time.Hour
	// blobAPIVersionForDataPlane is the x-ms-version stamped on
	// OAuth-authenticated data-plane calls.
	blobAPIVersionForDataPlane = "2023-11-03"
)

// Storage is the azblob StorageProvider.
type Storage struct {
	// account + endpoint: endpoint is https://<account>.blob.core.windows.net
	// (storage.endpoint config key; contract tests swap in httptest).
	account   string
	endpoint  string
	container string
	prefix    string
	// Tokens resolves the ambient AAD token (user-delegation keys).
	Tokens *TokenProvider
	// HTTPClient overrides the client (tests).
	HTTPClient *http.Client
	now        func() time.Time
}

// NewStorage builds the azblob provider from the §3.1 storage config:
// endpoint = https://<account>.blob.core.windows.net, bucket = the
// container, prefix = the workspace root.
func NewStorage(endpoint, bucket, prefix string, tokens *TokenProvider) (*Storage, error) {
	host := strings.TrimPrefix(strings.TrimPrefix(endpoint, "https://"), "http://")
	account := strings.Split(host, ".")[0]
	if account == "" || bucket == "" {
		return nil, fmt.Errorf("azblob: endpoint account and bucket (container) are required")
	}
	if prefix == "" {
		prefix = "solti-workspaces"
	}
	if tokens == nil {
		tokens = NewTokenProvider()
	}
	return &Storage{
		account:   account,
		endpoint:  strings.TrimSuffix(endpoint, "/"),
		container: bucket,
		prefix:    prefix,
		Tokens:    tokens,
		now:       time.Now,
	}, nil
}

// Name implements StorageProvider (§3.3).
func (s *Storage) Name() string { return "azblob" }

// EnsureWorkspace implements StorageProvider: create-if-missing the
// container, return the workspace location.
func (s *Storage) EnsureWorkspace(ctx context.Context, projectID string) (storage.Location, error) {
	q := url.Values{"restype": {"container"}}
	status, body, err := s.dataPlane(ctx, http.MethodPut, "/"+s.container, q, nil, nil)
	if err != nil {
		return storage.Location{}, err
	}
	switch {
	case status == http.StatusCreated:
	case status == http.StatusConflict: // 409 ContainerAlreadyExists
	case status >= 200 && status < 300:
	default:
		return storage.Location{}, fmt.Errorf("%w: create container %s: HTTP %d %s", compute.ErrProviderUnavailable, s.container, status, truncateForMsg(body))
	}
	return storage.Location{Bucket: s.container, Prefix: s.prefix + "/" + projectID}, nil
}

// PresignPut implements StorageProvider: user-delegation-SAS PUT URL
// (blob perms "cw": create + write for PutBlob).
func (s *Storage) PresignPut(ctx context.Context, loc storage.Location, key string, ttl time.Duration) (string, error) {
	return s.presign(ctx, "cw", loc.Bucket, key, ttl)
}

// PresignGet implements StorageProvider: user-delegation-SAS GET URL
// (blob perms "r").
func (s *Storage) PresignGet(ctx context.Context, loc storage.Location, key string, ttl time.Duration) (string, error) {
	return s.presign(ctx, "r", loc.Bucket, key, ttl)
}

// blobListPage is one list-blobs page.
type blobListPage struct {
	Blobs []struct {
		Name string `xml:"Name"`
	} `xml:"Blobs>Blob"`
	NextMarker string `xml:"NextMarker"`
}

// DeletePrefix implements StorageProvider: paginated blob list +
// per-blob delete (Blob Storage has no multi-delete; 404 deletes are
// tolerated as already-gone).
func (s *Storage) DeletePrefix(ctx context.Context, loc storage.Location, prefix string) error {
	marker := ""
	for {
		q := url.Values{
			"restype": {"container"},
			"comp":    {"list"},
			"prefix":  {prefix},
		}
		if marker != "" {
			q.Set("marker", marker)
		}
		status, body, err := s.dataPlane(ctx, http.MethodGet, "/"+loc.Bucket, q, nil, nil)
		if err != nil {
			return fmt.Errorf("azblob: list blobs: %w", err)
		}
		if status != http.StatusOK {
			return fmt.Errorf("%w: list blobs: HTTP %d %s", compute.ErrProviderUnavailable, status, truncateForMsg(body))
		}
		var page blobListPage
		if err := xml.Unmarshal(body, &page); err != nil {
			return fmt.Errorf("azblob: decode blob list: %w", err)
		}
		for _, b := range page.Blobs {
			status, body, err := s.dataPlane(ctx, http.MethodDelete, "/"+loc.Bucket+"/"+escapeBlobPath(b.Name), url.Values{}, nil, nil)
			if err != nil {
				return fmt.Errorf("azblob: delete blob: %w", err)
			}
			if status != http.StatusAccepted && status != http.StatusNotFound && (status < 200 || status >= 300) {
				return fmt.Errorf("%w: delete blob %s: HTTP %d %s", compute.ErrProviderUnavailable, b.Name, status, truncateForMsg(body))
			}
		}
		if page.NextMarker == "" {
			return nil
		}
		marker = page.NextMarker
	}
}

// dataPlane performs an OAuth-authenticated Blob service call.
func (s *Storage) dataPlane(ctx context.Context, method, path string, query url.Values, body []byte, extraHeaders map[string]string) (int, []byte, error) {
	token, err := s.Tokens.BlobToken(ctx)
	if err != nil {
		return 0, nil, err
	}
	u := s.endpoint + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	var reader io.Reader
	if body != nil {
		reader = strings.NewReader(string(body))
	}
	req, err := http.NewRequestWithContext(ctx, method, u, reader)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("x-ms-version", blobAPIVersionForDataPlane)
	for k, v := range extraHeaders {
		req.Header.Set(k, v)
	}
	client := s.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("%w: blob %s %s: %v", compute.ErrProviderUnavailable, method, path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	return resp.StatusCode, raw, err
}

// delegationKey is the user-delegation-key response: the fields are
// DIRECT children of the <UserDelegationKey> root (encoding/xml
// descends into the root, so no wrapper field).
type delegationKey struct {
	SignedOid     string `xml:"SignedOid"`
	SignedTid     string `xml:"SignedTid"`
	SignedStart   string `xml:"SignedStart"`
	SignedExpiry  string `xml:"SignedExpiry"`
	SignedService string `xml:"SignedService"`
	SignedVersion string `xml:"SignedVersion"`
	Value         string `xml:"Value"`
}

// presign builds a user-delegation SAS URL (service SAS over a blob
// resource). The string-to-sign field order is the documented
// 2023-11-03 set with only the required fields populated:
//
//	signedPermissions, signedStart, signedExpiry, canonicalizedResource,
//	signedIdentifier(""), signedIP(""), signedProtocol, signedVersion,
//	signedResource, signedTimestamp(""), signedEncryptionScope("")
func (s *Storage) presign(ctx context.Context, permissions, bucket, key string, ttl time.Duration) (string, error) {
	now := s.now().UTC()
	if ttl <= 0 {
		ttl = time.Hour
	}
	if ttl > sasLifetime {
		ttl = sasLifetime
	}
	start := now.Add(-5 * time.Minute).Format("2006-01-02T15:04:05Z")
	expiry := now.Add(ttl).Format("2006-01-02T15:04:05Z")

	// 1. User-delegation key (OAuth on the storage account).
	kq := url.Values{"restype": {"account"}, "comp": {"userdelegationkey"}}
	body := []byte(fmt.Sprintf("<Key><Start>%s</Start><Expiry>%s</Expiry></Key>", start, expiry))
	status, raw, err := s.dataPlane(ctx, http.MethodPost, "/"+bucket, kq, body, nil)
	if err != nil {
		return "", err
	}
	if status < 200 || status >= 300 {
		return "", fmt.Errorf("%w: user-delegation key: HTTP %d %s", compute.ErrProviderUnavailable, status, truncateForMsg(raw))
	}
	var dk delegationKey
	if err := xml.Unmarshal(raw, &dk); err != nil {
		return "", fmt.Errorf("azblob: decode delegation key: %w", err)
	}
	d := dk
	if d.Value == "" {
		return "", fmt.Errorf("%w: user-delegation key response missing Value", compute.ErrProviderUnavailable)
	}
	keyBytes, err := base64.StdEncoding.DecodeString(d.Value)
	if err != nil {
		return "", fmt.Errorf("azblob: delegation key value is not base64: %w", err)
	}

	// 2. SAS string-to-sign + signature (HMAC-SHA256 with the
	// delegation key, base64-encoded like the blob service expects).
	canonResource := "/blob/" + s.account + "/" + bucket + "/" + key
	stringToSign := strings.Join([]string{
		permissions,
		start,
		expiry,
		canonResource,
		"",      // signedIdentifier
		"",      // signedIP
		"https", // signedProtocol
		sasAPIVersion,
		"b", // signedResource (blob)
		"",  // signedTimestamp
		"",  // signedEncryptionScope
	}, "\n")
	mac := hmac.New(sha256.New, keyBytes)
	mac.Write([]byte(stringToSign))
	signature := base64.StdEncoding.EncodeToString(mac.Sum(nil))

	// 3. Assemble the URL (sorted params → deterministic shape).
	q := map[string]string{
		"sp":    permissions,
		"st":    start,
		"se":    expiry,
		"sv":    sasAPIVersion,
		"sr":    "b",
		"spr":   "https",
		"sig":   signature,
		"skoid": d.SignedOid,
		"sktid": d.SignedTid,
		"skt":   d.SignedStart,
		"ske":   d.SignedExpiry,
		"sks":   d.SignedService,
	}
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		parts = append(parts, k+"="+url.QueryEscape(q[k]))
	}
	return s.endpoint + "/" + bucket + "/" + escapeBlobPath(key) + "?" + strings.Join(parts, "&"), nil
}

// escapeBlobPath escapes a blob key path (SigV4-style unreserved rule).
func escapeBlobPath(p string) string {
	var b strings.Builder
	for _, r := range []byte(p) {
		if (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') ||
			r == '-' || r == '.' || r == '_' || r == '~' || r == '/' {
			b.WriteByte(r)
		} else {
			fmt.Fprintf(&b, "%%%02X", r)
		}
	}
	return b.String()
}
