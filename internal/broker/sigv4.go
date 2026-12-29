// Minimal AWS SigV4 request signing (no SDK dependency): used by the
// STS minter and the AWS Secrets Manager source to call the services'
// HTTP APIs with the host-attached identity (B-3). Signs the payload
// (hash in x-amz-content-sha256) — the standard for query/JSON APIs.

package broker

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"
)

// signAWS mutates req with the SigV4 Authorization header and the
// x-amz-date / x-amz-security-token / x-amz-content-sha256 headers.
func signAWS(req *http.Request, creds AWSHostCredentials, region, service string, payload []byte, now time.Time) error {
	if creds.AccessKeyID == "" || creds.SecretAccessKey == "" {
		return fmt.Errorf("broker: sigv4: no host AWS identity")
	}
	if req.Header.Get("Host") == "" && req.URL.Host != "" {
		req.Header.Set("Host", req.URL.Host)
	}
	amzDate := now.UTC().Format("20060102T150405Z")
	dateStamp := now.UTC().Format("20060102")
	payloadHash := sha256Hex(payload)
	req.Header.Set("X-Amz-Date", amzDate)
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)
	if creds.SessionToken != "" {
		req.Header.Set("X-Amz-Security-Token", creds.SessionToken)
	}

	// Canonical headers: lowercase names, sorted, trimmed values.
	var headerNames []string
	headers := map[string]string{}
	for name, vals := range req.Header {
		lower := strings.ToLower(name)
		// Authorization itself is never part of the canonical set.
		if lower == "authorization" {
			continue
		}
		headers[lower] = strings.TrimSpace(strings.Join(vals, ","))
		headerNames = append(headerNames, lower)
	}
	sort.Strings(headerNames)
	var canonHeaders strings.Builder
	for _, name := range headerNames {
		canonHeaders.WriteString(name)
		canonHeaders.WriteString(":")
		canonHeaders.WriteString(headers[name])
		canonHeaders.WriteString("\n")
	}
	signedHeaders := strings.Join(headerNames, ";")

	// Canonical query string from the request URL.
	query := canonicalQuery(req.URL.RawQuery)

	canonicalRequest := strings.Join([]string{
		req.Method,
		canonicalURI(req.URL.EscapedPath()),
		query,
		canonHeaders.String(),
		signedHeaders,
		payloadHash,
	}, "\n")

	scope := strings.Join([]string{dateStamp, region, service, "aws4_request"}, "/")
	stringToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256",
		amzDate,
		scope,
		sha256Hex([]byte(canonicalRequest)),
	}, "\n")

	key := hmacSHA256(hmacSHA256(hmacSHA256(hmacSHA256([]byte("AWS4"+creds.SecretAccessKey), dateStamp), region), service), "aws4_request")
	signature := hex.EncodeToString(hmacSHA256(key, stringToSign))

	req.Header.Set("Authorization", fmt.Sprintf(
		"AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		creds.AccessKeyID, scope, signedHeaders, signature))
	return nil
}

func canonicalURI(path string) string {
	if path == "" {
		return "/"
	}
	return path
}

// canonicalQuery re-encodes the raw query sorted by key then value
// (SigV4 requires lexicographic ordering; values keep percent-encoding
// as produced by url.Values.Encode, which sorts and escapes already).
func canonicalQuery(rawQuery string) string {
	if rawQuery == "" {
		return ""
	}
	pairs := strings.Split(rawQuery, "&")
	sort.Strings(pairs)
	return strings.Join(pairs, "&")
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func hmacSHA256(key []byte, data string) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(data))
	return mac.Sum(nil)
}

// awsHostCredentialsFromEnv reads the standard AWS identity env
// contract (IRSA / instance profile injected).
func awsHostCredentialsFromEnv(getenv func(string) string, region string) AWSHostCredentials {
	return AWSHostCredentials{
		AccessKeyID:     getenv("AWS_ACCESS_KEY_ID"),
		SecretAccessKey: getenv("AWS_SECRET_ACCESS_KEY"),
		SessionToken:    getenv("AWS_SESSION_TOKEN"),
		Region:          region,
	}
}
