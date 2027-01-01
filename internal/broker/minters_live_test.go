// Live STS leg (G-BROKER): runs only when SOLTI_LIVE_BROKER_ROLE_ARN is
// set. Verifies STSMinter's real-wire behaviour — SigV4 with a dedicated
// host identity, session-tag propagation (the target role's trust policy
// requires the solti:session_id request tag), XML result parsing — and
// then turns the minted session credentials around on a signed
// GetCallerIdentity call, asserting the assumed-role principal shape.
// Everything else stays on fakes (never live).

package broker

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

func TestLiveSTSMinter(t *testing.T) {
	roleARN := os.Getenv("SOLTI_LIVE_BROKER_ROLE_ARN")
	if roleARN == "" {
		t.Skip("SOLTI_LIVE_BROKER_ROLE_ARN not set; live STS leg skipped")
	}
	region := os.Getenv("AWS_REGION")
	if region == "" {
		region = "us-east-1"
	}
	creds := AWSHostCredentials{
		AccessKeyID:     os.Getenv("AWS_ACCESS_KEY_ID"),
		SecretAccessKey: os.Getenv("AWS_SECRET_ACCESS_KEY"),
		SessionToken:    os.Getenv("AWS_SESSION_TOKEN"),
		Region:          region,
	}
	if creds.AccessKeyID == "" || creds.SecretAccessKey == "" {
		t.Skip("host AWS identity (AWS_ACCESS_KEY_ID/AWS_SECRET_ACCESS_KEY) not set; live STS leg skipped")
	}

	m := &STSMinter{Creds: creds}
	out, err := m.AssumeRole(context.Background(), AssumeRoleRequest{
		RoleARN:   roleARN,
		SessionID: "live-broker",
		Tags: map[string]string{
			"solti:session_id":      "sess-live-1",
			"solti:cron_session_id": "cron-live-1",
		},
		Duration: time.Hour,
	})
	if err != nil {
		t.Fatalf("AssumeRole: %v", err)
	}
	if out.AccessKeyID == "" || out.SecretAccessKey == "" || out.SessionToken == "" {
		t.Fatal("minted credentials incomplete")
	}
	if out.Expiration.Before(time.Now().Add(50 * time.Minute)) {
		t.Fatalf("minted session expires too early: %v", out.Expiration)
	}
	t.Logf("minted session credentials ok, expiry %s", out.Expiration.Format(time.RFC3339))

	// Minted-creds round trip: signed GetCallerIdentity must show the
	// assumed-role principal with the broker's session name.
	sess := AWSHostCredentials{
		AccessKeyID:     out.AccessKeyID,
		SecretAccessKey: out.SecretAccessKey,
		SessionToken:    out.SessionToken,
		Region:          region,
	}
	body := []byte("Action=GetCallerIdentity&Version=2011-06-15")
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
		"https://sts."+region+".amazonaws.com/", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("caller identity request: %v", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if err := signAWS(req, sess, region, "sts", body, time.Now()); err != nil {
		t.Fatalf("sign minted creds: %v", err)
	}
	resp, err := httpClient(nil).Do(req)
	if err != nil {
		t.Fatalf("caller identity call: %v", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read caller identity response: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("caller identity status %d: %d bytes", resp.StatusCode, len(raw))
	}
	var id struct {
		Result struct {
			Arn string `xml:"Arn"`
		} `xml:"GetCallerIdentityResult"`
	}
	if err := xml.Unmarshal(raw, &id); err != nil {
		t.Fatalf("caller identity xml: %v", err)
	}
	const wantPrefix = "assumed-role/solti-broker-live-test/solti-live-broker"
	if !strings.Contains(id.Result.Arn, wantPrefix) {
		t.Fatalf("caller identity arn = %s, want it to contain %q", fmt.Sprintf("%s", id.Result.Arn), wantPrefix)
	}
	t.Logf("minted-creds caller identity: %s", id.Result.Arn)
}
