// SigV4 request signing for the AWS Query/REST protocols (EC2, SSM) —
// pure stdlib, mirroring the S3 signer proven against live stores in
// internal/provider/s3compat (same AWS signature spec, different
// canonical-request shape: these calls carry the request parameters in
// the form body, not the URL).
package aws

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"sort"
	"strings"
	"time"
)

const (
	awsAlgorithm  = "AWS4-HMAC-SHA256"
	awsTimeFormat = "20060102T150405Z"
	awsDateFormat = "20060102"
)

// signQueryRequest signs a form-encoded API call (EC2 Query
// protocol): the payload hash covers the form body; the canonical query
// is empty. Session-token credentials add X-Amz-Security-Token to the
// signed headers.
func signQueryRequest(req *http.Request, body []byte, creds *Credentials, region, service string, now time.Time) {
	signRequest(req, body, creds, region, service, []string{}, now)
}

// signJSONRequest signs an AWS JSON-protocol call (SSM): the X-Amz-Target
// header selects the operation and must be part of the signed headers.
func signJSONRequest(req *http.Request, body []byte, creds *Credentials, region, service string, now time.Time) {
	signRequest(req, body, creds, region, service, []string{"x-amz-target"}, now)
}

// signRequest is the shared SigV4 core: canonical headers = content-type,
// host, the x-amz set, plus any extraHeaders (sorted).
func signRequest(req *http.Request, body []byte, creds *Credentials, region, service string, extraHeaders []string, now time.Time) {
	payloadHash := sha256Hex(body)
	amzDate := now.UTC().Format(awsTimeFormat)
	date := now.UTC().Format(awsDateFormat)
	req.Header.Set("X-Amz-Date", amzDate)
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)
	if creds.SessionToken != "" {
		req.Header.Set("X-Amz-Security-Token", creds.SessionToken)
	}

	// Canonical headers: exactly the signed set, always sorted. (Values
	// for headers listed in extraHeaders must already be set by the
	// caller.)
	type header struct{ name, value string }
	headers := []header{
		{"content-type", req.Header.Get("Content-Type")},
		{"host", req.Host},
		{"x-amz-content-sha256", payloadHash},
		{"x-amz-date", amzDate},
	}
	for _, name := range extraHeaders {
		headers = append(headers, header{name, req.Header.Get(name)})
	}
	if creds.SessionToken != "" {
		headers = append(headers, header{"x-amz-security-token", creds.SessionToken})
	}
	sort.Slice(headers, func(i, j int) bool { return headers[i].name < headers[j].name })
	var canonicalHeaders strings.Builder
	var signedNames []string
	for _, h := range headers {
		signedNames = append(signedNames, h.name)
		canonicalHeaders.WriteString(h.name + ":" + h.value + "\n")
	}
	signedHeaders := strings.Join(signedNames, ";")

	canonicalRequest := strings.Join([]string{
		req.Method,
		req.URL.EscapedPath(),
		"", // no query parameters — these APIs carry params in the body
		canonicalHeaders.String(),
		signedHeaders,
		payloadHash,
	}, "\n")
	scope := strings.Join([]string{date, region, service, "aws4_request"}, "/")
	stringToSign := strings.Join([]string{
		awsAlgorithm,
		amzDate,
		scope,
		sha256Hex([]byte(canonicalRequest)),
	}, "\n")
	signature := hex.EncodeToString(hmacSHA256(signingKey(creds.SecretKey, date, region, service), []byte(stringToSign)))
	req.Header.Set("Authorization", awsAlgorithm+" Credential="+creds.AccessKeyID+"/"+scope+
		", SignedHeaders="+signedHeaders+", Signature="+signature)
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func hmacSHA256(key, data []byte) []byte {
	h := hmac.New(sha256.New, key)
	h.Write(data)
	return h.Sum(nil)
}

func signingKey(secret, date, region, service string) []byte {
	kDate := hmacSHA256([]byte("AWS4"+secret), []byte(date))
	kRegion := hmacSHA256(kDate, []byte(region))
	kService := hmacSHA256(kRegion, []byte(service))
	return hmacSHA256(kService, []byte("aws4_request"))
}
