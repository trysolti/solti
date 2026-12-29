package broker

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func base64Encode(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

// stsFake is an STS endpoint that verifies the SigV4 signature with the
// shared host secret (real verification, not shape checks) and asserts
// the §7.6 session tags before returning credentials.
func stsFake(t *testing.T, secret string, saw *AssumeRoleRequest) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			http.Error(w, "form", http.StatusBadRequest)
			return
		}
		tags := map[string]string{}
		for i := 1; ; i++ {
			key := r.Form.Get(fmt.Sprintf("Tags.member.%d.Key", i))
			if key == "" {
				break
			}
			tags[key] = r.Form.Get(fmt.Sprintf("Tags.member.%d.Value", i))
		}
		*saw = AssumeRoleRequest{
			RoleARN:   r.Form.Get("RoleArn"),
			SessionID: r.Form.Get("RoleSessionName"),
			Tags:      tags,
		}
		if saw.Tags["solti:session_id"] == "" {
			http.Error(w, "missing solti:session_id session tag (G-BROKER)", http.StatusBadRequest)
			return
		}
		if !verifyAWSRequest(r, "AKIDEXAMPLE", secret, "us-east-1", "sts", t) {
			http.Error(w, "signature verification failed", http.StatusForbidden)
			return
		}
		_ = xml.NewEncoder(w).Encode(struct {
			XMLName xml.Name `xml:"AssumeRoleResponse"`
			Result  struct {
				Credentials struct {
					AccessKeyID     string `xml:"AccessKeyId"`
					SecretAccessKey string `xml:"SecretAccessKey"`
					SessionToken    string `xml:"SessionToken"`
					Expiration      string `xml:"Expiration"`
				} `xml:"AssumeRoleResult>Credentials"`
			} `xml:"AssumeRoleResult"`
		}{Result: struct {
			Credentials struct {
				AccessKeyID     string `xml:"AccessKeyId"`
				SecretAccessKey string `xml:"SecretAccessKey"`
				SessionToken    string `xml:"SessionToken"`
				Expiration      string `xml:"Expiration"`
			} `xml:"AssumeRoleResult>Credentials"`
		}{Credentials: struct {
			AccessKeyID     string `xml:"AccessKeyId"`
			SecretAccessKey string `xml:"SecretAccessKey"`
			SessionToken    string `xml:"SessionToken"`
			Expiration      string `xml:"Expiration"`
		}{AccessKeyID: "ASIA-NEW", SecretAccessKey: "sec-new", SessionToken: "tok-new", Expiration: "2026-01-01T01:00:00Z"}}})
	}))
}

// verifyAWSRequest recomputes the SigV4 signature server-side from the
// received request and compares it with the Authorization header.
func verifyAWSRequest(r *http.Request, accessKey, secret, region, service string, t *testing.T) bool {
	t.Helper()
	auth := r.Header.Get("Authorization")
	const prefix = "AWS4-HMAC-SHA256 Credential="
	if !strings.HasPrefix(auth, prefix) {
		t.Logf("authorization header malformed: %q", auth)
		return false
	}
	rest := strings.TrimPrefix(auth, prefix)
	credParts := strings.SplitN(rest, ", ", 2)
	scope := strings.SplitN(credParts[0], "/", 5)
	if len(scope) != 5 || scope[0] != accessKey || scope[4] != "aws4_request" {
		t.Logf("credential scope malformed: %v", scope)
		return false
	}
	if scope[2] != region || scope[3] != service {
		t.Logf("scope region/service = %s/%s", scope[2], scope[3])
		return false
	}
	sigIdx := strings.Index(credParts[1], "Signature=")
	gotSig := credParts[1][sigIdx+len("Signature="):]
	signedHeaders := strings.TrimSuffix(strings.TrimPrefix(credParts[1][:sigIdx], "SignedHeaders="), ", ")

	// Rebuild the canonical request from the received headers.
	names := strings.Split(signedHeaders, ";")
	var canon strings.Builder
	for _, name := range names {
		value := ""
		switch name {
		case "host":
			value = r.Host
		default:
			value = r.Header.Get(name)
		}
		if name == "content-type" && value == "" {
			value = r.Header.Get("Content-Type")
		}
		canon.WriteString(name + ":" + value + "\n")
	}
	payloadHash := r.Header.Get("X-Amz-Content-Sha256")
	canonical := strings.Join([]string{r.Method, r.URL.EscapedPath(), canonicalQuery(r.URL.RawQuery), canon.String(), signedHeaders, payloadHash}, "\n")
	amzDate := r.Header.Get("X-Amz-Date")
	stringToSign := strings.Join([]string{"AWS4-HMAC-SHA256", amzDate, scope[1] + "/" + scope[2] + "/" + scope[3] + "/" + scope[4], sha256Hex([]byte(canonical))}, "\n")
	key := hmacSHA256(hmacSHA256(hmacSHA256(hmacSHA256([]byte("AWS4"+secret), scope[1]), scope[2]), scope[3]), scope[4])
	return hexEncode(hmacSHA256(key, stringToSign)) == gotSig
}

func hexEncode(b []byte) string {
	const hexDigits = "0123456789abcdef"
	out := make([]byte, 0, len(b)*2)
	for _, c := range b {
		out = append(out, hexDigits[c>>4], hexDigits[c&0x0f])
	}
	return string(out)
}

func TestSTSMinterSignsAndTagsSessions(t *testing.T) {
	var saw AssumeRoleRequest
	srv := stsFake(t, "host-secret", &saw)
	defer srv.Close()

	m := &STSMinter{
		Endpoint: srv.URL,
		Creds:    AWSHostCredentials{AccessKeyID: "AKIDEXAMPLE", SecretAccessKey: "host-secret", SessionToken: "host-tok", Region: "us-east-1"},
		Now:      func() time.Time { return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC) },
	}
	creds, err := m.AssumeRole(context.Background(), AssumeRoleRequest{
		RoleARN:       "arn:aws:iam::123:role/solti-runs",
		SessionID:     "sess-uuid-1",
		CronSessionID: "cron-uuid-9",
		Tags: map[string]string{
			"solti:session_id":      "sess-uuid-1",
			"solti:cron_session_id": "cron-uuid-9",
		},
		Duration: 900 * time.Second,
	})
	if err != nil {
		t.Fatalf("AssumeRole: %v", err)
	}
	if creds.AccessKeyID != "ASIA-NEW" || creds.SessionToken != "tok-new" || creds.Expiration.IsZero() {
		t.Fatalf("creds = %+v", creds)
	}
	// §7.6 tag propagation, asserted on the wire (G-BROKER).
	if saw.Tags["solti:session_id"] != "sess-uuid-1" || saw.Tags["solti:cron_session_id"] != "cron-uuid-9" {
		t.Fatalf("wire session tags = %v", saw.Tags)
	}
	if !strings.HasPrefix(saw.SessionID, "solti-") {
		t.Fatalf("RoleSessionName = %q", saw.SessionID)
	}
}

func TestGCPTokenMinterRequestsScopesAndLifetime(t *testing.T) {
	var gotScope []string
	var gotLifetime string
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		if !strings.HasSuffix(r.URL.Path, "/projects/-/serviceAccounts/runs@proj.iam.gserviceaccount.com:generateAccessToken") {
			http.Error(w, "path", http.StatusBadRequest)
			return
		}
		var body struct {
			Scope    []string `json:"scope"`
			Lifetime string   `json:"lifetime"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotScope = body.Scope
		gotLifetime = body.Lifetime
		_ = json.NewEncoder(w).Encode(map[string]any{"accessToken": "ya29-minted", "expireTime": "2026-01-01T12:00:00Z"})
	}))
	defer srv.Close()

	m := &GCPTokenMinter{Endpoint: srv.URL + "/projects/-/serviceAccounts/", TokenSource: func(context.Context, []string) (string, error) { return "host-bearer", nil }}
	tok, err := m.GenerateAccessToken(context.Background(), AccessTokenRequest{
		ServiceAccount: "runs@proj.iam.gserviceaccount.com",
		Scopes:         []string{"https://www.googleapis.com/auth/cloud-platform"},
		Lifetime:       3600 * time.Second,
	})
	if err != nil {
		t.Fatalf("GenerateAccessToken: %v", err)
	}
	if tok.Token != "ya29-minted" || tok.Expiry.IsZero() {
		t.Fatalf("token = %+v", tok)
	}
	if gotAuth != "Bearer host-bearer" {
		t.Fatalf("authorization = %q", gotAuth)
	}
	if gotLifetime != "3600s" || len(gotScope) != 1 || gotScope[0] != "https://www.googleapis.com/auth/cloud-platform" {
		t.Fatalf("scope=%v lifetime=%q", gotScope, gotLifetime)
	}
}
