// Contract tests for the AWS provider (solti-oss spec §3.2/§3.3/§7.4,
// G-PROV: aws exercised via contract tests + the capped live round
// trip). The httptest fakes verify request SHAPES (spot model, no SSH
// key material, managed tags, delete-on-termination, form encoding)
// AND recompute the SigV4 signature independently — the signing chain
// is proven, not assumed.
package aws

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/solti-oss/solti/internal/provider/compute"
)

const (
	testAccessKey = "AKIDEXAMPLETESTKEY"
	testSecretKey = "wJalrXUtnFEMItest-secret-key-example7MDON"
	testRegion    = "us-east-1"
)

func testCompute(t *testing.T, handler http.HandlerFunc) *Compute {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return &Compute{
		Region:     testRegion,
		Creds:      &Credentials{AccessKeyID: testAccessKey, SecretKey: testSecretKey, Source: "test"},
		HTTPClient: srv.Client(),
		ec2Base:    srv.URL,
		ssmBase:    srv.URL,
		now:        func() time.Time { return time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC) },
	}
}

// parseForm decodes the request body into url.Values (Query protocol).
func parseForm(t *testing.T, r *http.Request) url.Values {
	t.Helper()
	raw, err := io.ReadAll(io.LimitReader(r.Body, 16<<20))
	if err != nil {
		t.Fatalf("read form: %v", err)
	}
	v, err := url.ParseQuery(string(raw))
	if err != nil {
		t.Fatalf("parse form: %v", err)
	}
	return v
}

// signedForm verifies the request signature and returns the parsed form
// (reads the body exactly once).
func signedForm(t *testing.T, r *http.Request) url.Values {
	t.Helper()
	raw, err := io.ReadAll(io.LimitReader(r.Body, 16<<20))
	if err != nil {
		t.Fatalf("read form: %v", err)
	}
	verifySigV4(t, r, raw)
	v, err := url.ParseQuery(string(raw))
	if err != nil {
		t.Fatalf("parse form: %v", err)
	}
	return v
}

// verifySigV4 recomputes the signature independently (the canonical
// request is rebuilt from the request itself) and fails the test on any
// mismatch.
func verifySigV4(t *testing.T, r *http.Request, body []byte) {
	t.Helper()
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 ") {
		t.Fatalf("missing SigV4 Authorization header: %q", auth)
	}
	amzDate := r.Header.Get("X-Amz-Date")
	if amzDate == "" {
		t.Fatal("missing X-Amz-Date")
	}
	const date = "20261223"
	scope := date + "/" + testRegion + "/ec2/aws4_request"
	payloadHash := sha256Hex(body)
	headers := []struct{ name, value string }{
		{"content-type", r.Header.Get("Content-Type")},
		{"host", r.Host},
		{"x-amz-content-sha256", payloadHash},
		{"x-amz-date", amzDate},
	}
	var canonicalHeaders strings.Builder
	var names []string
	for _, h := range headers {
		names = append(names, h.name)
		canonicalHeaders.WriteString(h.name + ":" + h.value + "\n")
	}
	signedHeaders := strings.Join(names, ";")
	if !strings.Contains(auth, "SignedHeaders="+signedHeaders+",") {
		t.Fatalf("SignedHeaders mismatch: %q vs %q", auth, signedHeaders)
	}
	canonical := strings.Join([]string{r.Method, r.URL.EscapedPath(), "", canonicalHeaders.String(), signedHeaders, payloadHash}, "\n")
	sts := strings.Join([]string{"AWS4-HMAC-SHA256", amzDate, scope, sha256Hex([]byte(canonical))}, "\n")
	kDate := hmacSHA256([]byte("AWS4"+testSecretKey), []byte(date))
	kRegion := hmacSHA256(kDate, []byte(testRegion))
	kService := hmacSHA256(kRegion, []byte("ec2"))
	kSigning := hmacSHA256(kService, []byte("aws4_request"))
	want := hex.EncodeToString(hmacSHA256(kSigning, []byte(sts)))
	if !strings.Contains(auth, "Signature="+want) {
		t.Fatalf("signature mismatch: got %q want …%s", auth, want[len(want)-12:])
	}
}

func TestSignerGolden(t *testing.T) {
	// The signer must produce the documented canonical shape: form body
	// hash in X-Amz-Content-Sha256, canonical headers host+the x-amz
	// set, empty canonical query.
	body := "Action=DescribeInstances&Version=2016-11-15"
	req, err := http.NewRequest(http.MethodPost, "https://ec2."+testRegion+".amazonaws.com/", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	creds := &Credentials{AccessKeyID: testAccessKey, SecretKey: testSecretKey}
	signQueryRequest(req, []byte(body), creds, testRegion, "ec2", time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC))
	if got := req.Header.Get("X-Amz-Content-Sha256"); got != sha256Hex([]byte(body)) {
		t.Fatalf("payload hash header = %q", got)
	}
	auth := req.Header.Get("Authorization")
	for _, want := range []string{
		"Credential=" + testAccessKey + "/20261223/" + testRegion + "/ec2/aws4_request",
		"SignedHeaders=content-type;host;x-amz-content-sha256;x-amz-date",
	} {
		if !strings.Contains(auth, want) {
			t.Fatalf("Authorization missing %q: %q", want, auth)
		}
	}
	// Session-token credentials must sign the token header.
	creds.SessionToken = "session-token-abc"
	req2, _ := http.NewRequest(http.MethodPost, "https://ec2."+testRegion+".amazonaws.com/", strings.NewReader(body))
	req2.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	signQueryRequest(req2, []byte(body), creds, testRegion, "ec2", time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC))
	if req2.Header.Get("X-Amz-Security-Token") != "session-token-abc" {
		t.Fatal("session token header missing")
	}
	if !strings.Contains(req2.Header.Get("Authorization"), "x-amz-security-token") {
		t.Fatalf("signed headers must include the token: %q", req2.Header.Get("Authorization"))
	}
}

func TestCredentialsFromEnv(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "env-key")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "env-secret")
	t.Setenv("AWS_SESSION_TOKEN", "env-token")
	creds, err := ResolveCredentials(context.Background())
	if err != nil {
		t.Fatalf("ResolveCredentials: %v", err)
	}
	if creds.AccessKeyID != "env-key" || creds.SecretKey != "env-secret" || creds.SessionToken != "env-token" || creds.Source != "env" {
		t.Fatalf("creds = %+v", creds)
	}
}

func TestCredentialsFromSharedConfig(t *testing.T) {
	dir := t.TempDir()
	credsFile := filepath.Join(dir, "credentials")
	os.WriteFile(credsFile, []byte("[default]\naws_access_key_id = old\n\n[solti]\naws_access_key_id = profile-key\naws_secret_access_key = profile-secret\naws_session_token = profile-token\n"), 0o600)
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", credsFile)
	t.Setenv("AWS_PROFILE", "solti")
	os.Unsetenv("AWS_ACCESS_KEY_ID")
	os.Unsetenv("AWS_SECRET_ACCESS_KEY")
	creds, err := ResolveCredentials(context.Background())
	if err != nil {
		t.Fatalf("ResolveCredentials: %v", err)
	}
	if creds.AccessKeyID != "profile-key" || creds.Source != "shared-config" || creds.SessionToken != "profile-token" {
		t.Fatalf("creds = %+v", creds)
	}
}

func TestCredentialsFromWebIdentity(t *testing.T) {
	oldSTS := stsEndpoint
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.PostForm.Get("Action") != "AssumeRoleWithWebIdentity" || r.PostForm.Get("RoleArn") == "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"AssumeRoleWithWebIdentityResponse":{"AssumeRoleWithWebIdentityResult":{"Credentials":{"AccessKeyId":"sts-key","SecretAccessKey":"sts-secret","SessionToken":"sts-token","Expiration":"2026-12-23T13:00:00Z"}}}}`)
	}))
	defer srv.Close()
	stsEndpoint = srv.URL
	t.Cleanup(func() { stsEndpoint = oldSTS })

	tokenFile := filepath.Join(t.TempDir(), "token")
	os.WriteFile(tokenFile, []byte("web-identity-jwt"), 0o600)
	t.Setenv("AWS_WEB_IDENTITY_TOKEN_FILE", tokenFile)
	t.Setenv("AWS_ROLE_ARN", "arn:aws:iam::1:role/irsa")
	os.Unsetenv("AWS_ACCESS_KEY_ID")
	os.Unsetenv("AWS_SECRET_ACCESS_KEY")

	creds, err := ResolveCredentials(context.Background())
	if err != nil {
		t.Fatalf("ResolveCredentials: %v", err)
	}
	if creds.AccessKeyID != "sts-key" || creds.SessionToken != "sts-token" || creds.Source != "web-identity" {
		t.Fatalf("creds = %+v", creds)
	}
	if creds.Expiry.IsZero() {
		t.Fatal("session expiry not parsed")
	}
}

func TestCredentialsFromInstanceProfile(t *testing.T) {
	oldIMDS := imdsEndpoint
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/latest/api/token":
			w.Write([]byte("imds-token"))
		case "/latest/meta-data/iam/security-credentials/":
			w.Write([]byte("solti-role"))
		case "/latest/meta-data/iam/security-credentials/solti-role":
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"AccessKeyId":"imds-key","SecretAccessKey":"imds-secret","Token":"imds-token-value","Expiration":"2026-12-23T13:00:00Z"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	imdsEndpoint = srv.URL
	t.Cleanup(func() { imdsEndpoint = oldIMDS })
	os.Unsetenv("AWS_ACCESS_KEY_ID")
	os.Unsetenv("AWS_SECRET_ACCESS_KEY")

	creds, err := ResolveCredentials(context.Background())
	if err != nil {
		t.Fatalf("ResolveCredentials: %v", err)
	}
	if creds.AccessKeyID != "imds-key" || creds.Source != "imds" || creds.SessionToken != "imds-token-value" {
		t.Fatalf("creds = %+v", creds)
	}
}

func TestCredentialsExhaustedChain(t *testing.T) {
	oldSTS, oldIMDS := stsEndpoint, imdsEndpoint
	stsEndpoint = "http://127.0.0.1:1" // closed port
	imdsEndpoint = "http://127.0.0.1:1"
	t.Cleanup(func() { stsEndpoint, imdsEndpoint = oldSTS, oldIMDS })
	for _, k := range []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SHARED_CREDENTIALS_FILE", "AWS_WEB_IDENTITY_TOKEN_FILE", "AWS_ROLE_ARN"} {
		os.Unsetenv(k)
	}
	if _, err := ResolveCredentials(context.Background()); err == nil {
		t.Fatal("exhausted chain must fail closed")
	}
}

func TestProvisionSpotShapeAndSignature(t *testing.T) {
	var sawBody url.Values
	c := testCompute(t, func(w http.ResponseWriter, r *http.Request) {
		f := signedForm(t, r)
		switch f.Get("Action") {
		case "RunInstances":
			sawBody = f
			w.Write([]byte(`<RunInstancesResponse><instancesSet><item><instanceId>i-0abc123</instanceId><instanceType>t3.nano</instanceType><instanceState><code>0</code><name>pending</name></instanceState><placement><availabilityZone>us-east-1a</availabilityZone></placement></item></instancesSet></RunInstancesResponse>`))
		case "DescribeInstances":
			w.Write([]byte(`<DescribeInstancesResponse><reservationSet><item><instancesSet><item><instanceId>i-0abc123</instanceId><instanceState><code>16</code><name>running</name></instanceState></item></instancesSet></item></reservationSet></DescribeInstancesResponse>`))
		default:
			t.Errorf("unexpected action %q", f.Get("Action"))
		}
	})
	spec := compute.VMSpec{
		SessionID: "sess-1",
		Name:      "solti-s-1",
		Region:    testRegion,
		Zone:      "us-east-1a",
		Size:      compute.VMSize{Family: "t3.nano"},
		Spot:      true,
		DiskGB:    10,
		ImageRef:  "ami-0123456789abcdef0",
		UserData:  []byte("#cloud-config\nruncmd: []\n"),
		Labels:    map[string]string{"solti_cron_session": "cron-1"},
	}
	ref, err := c.Provision(context.Background(), spec)
	if err != nil {
		t.Fatalf("Provision: %v", err)
	}
	if ref.ProviderID != "i-0abc123" || ref.MetadataID != "i-0abc123" || ref.Zone != "us-east-1a" {
		t.Fatalf("ref = %+v", ref)
	}
	// Shape assertions: spot model + hygiene.
	for key, want := range map[string]string{
		"Action":                           "RunInstances",
		"ImageId":                          "ami-0123456789abcdef0",
		"InstanceType":                     "t3.nano",
		"Placement.AvailabilityZone":       "us-east-1a",
		"InstanceMarketOptions.MarketType": "spot",
		"InstanceMarketOptions.SpotOptions.SpotInstanceType":             "one-time",
		"InstanceMarketOptions.SpotOptions.InstanceInterruptionBehavior": "terminate",
		"BlockDeviceMapping.1.Ebs.DeleteOnTermination":                   "true",
		"BlockDeviceMapping.1.Ebs.VolumeSize":                            "10",
		"BlockDeviceMapping.1.Ebs.VolumeType":                            "gp3",
	} {
		if got := sawBody.Get(key); got != want {
			t.Fatalf("%s = %q, want %q", key, got, want)
		}
	}
	if sawBody.Get("UserData") == "" {
		t.Fatal("user data missing (must be base64 cloud-init)")
	}
	if _, err := base64Decode(sawBody.Get("UserData")); err != nil {
		t.Fatalf("UserData not base64: %v", err)
	}
	// No SSH key material, no instance profile (workers get no cloud
	// identity), no security group overrides.
	for _, banned := range []string{"KeyName", "IamInstanceProfile", "SecurityGroupId", "NetworkInterface"} {
		for k := range sawBody {
			if strings.HasPrefix(k, banned) {
				t.Fatalf("provision request carries %s (banned)", k)
			}
		}
	}
	tagKeyAt := func(i int) (string, string) {
		return sawBody.Get(fmt.Sprintf("TagSpecification.1.Tag.%d.Key", i)), sawBody.Get(fmt.Sprintf("TagSpecification.1.Tag.%d.Value", i))
	}
	foundManaged, foundSession, foundCron := false, false, false
	for i := 1; i <= 5; i++ {
		k, v := tagKeyAt(i)
		switch {
		case k == "solti_managed" && v == "true":
			foundManaged = true
		case k == "solti_session" && v == "sess-1":
			foundSession = true
		case k == "solti_cron_session" && v == "cron-1":
			foundCron = true
		}
	}
	if sawBody.Get("TagSpecification.1.ResourceType") != "instance" {
		t.Fatalf("TagSpecification resource type = %q", sawBody.Get("TagSpecification.1.ResourceType"))
	}
	if !foundManaged || !foundSession || !foundCron {
		t.Fatalf("managed/session/cron tags missing (managed=%v session=%v cron=%v): %v", foundManaged, foundSession, foundCron, sawBody)
	}
	// Non-spot requests must omit the market options.
	sawBody = nil
	spec.Spot = false
	if _, err := c.Provision(context.Background(), spec); err != nil {
		t.Fatalf("Provision non-spot: %v", err)
	}
	if sawBody.Get("InstanceMarketOptions.MarketType") != "" {
		t.Fatal("non-spot request carried market options")
	}
}

func TestStatusMapping(t *testing.T) {
	states := map[string]compute.VMState{
		"pending":       compute.StateProvisioning,
		"running":       compute.StateRunning,
		"shutting-down": compute.StateTerminated,
		"terminated":    compute.StateTerminated,
		"stopped":       compute.StateTerminated,
	}
	for ec2State, want := range states {
		c := testCompute(t, func(w http.ResponseWriter, r *http.Request) {
			f := signedForm(t, r)
			if f.Get("Action") != "DescribeInstances" {
				t.Errorf("action = %q", f.Get("Action"))
			}
			w.Write([]byte(fmt.Sprintf(`<DescribeInstancesResponse><reservationSet><item><instancesSet><item><instanceId>i-1</instanceId><instanceState><name>%s</name></instanceState></item></instancesSet></item></reservationSet></DescribeInstancesResponse>`, ec2State)))
		})
		got, err := c.Status(context.Background(), compute.VMRef{ProviderID: "i-1"})
		if err != nil {
			t.Fatalf("Status(%s): %v", ec2State, err)
		}
		if got != want {
			t.Fatalf("Status(%s) = %s, want %s", ec2State, got, want)
		}
	}
}

func TestStatusMissingInstance(t *testing.T) {
	c := testCompute(t, func(w http.ResponseWriter, r *http.Request) {
		signedForm(t, r)
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`<ErrorResponse><Errors><Error><Code>InvalidInstanceID.NotFound</Code><Message>The instance ID 'i-gone' does not exist</Message></Error></Errors></ErrorResponse>`))
	})
	_, err := c.Status(context.Background(), compute.VMRef{ProviderID: "i-gone"})
	if err == nil {
		t.Fatal("missing instance must error")
	}
	if err != nil && !strings.Contains(err.Error(), "vm not found") {
		t.Fatalf("error = %v (want ErrVMNotFound vocabulary)", err)
	}
}

func TestTeardownIdempotent(t *testing.T) {
	notFound := false
	c := testCompute(t, func(w http.ResponseWriter, r *http.Request) {
		f := signedForm(t, r)
		if f.Get("Action") != "TerminateInstances" {
			t.Errorf("action = %q", f.Get("Action"))
		}
		if f.Get("InstanceId.1") != "i-1" {
			t.Errorf("InstanceId.1 = %q", f.Get("InstanceId.1"))
		}
		if notFound {
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte(`<ErrorResponse><Errors><Error><Code>InvalidInstanceID.NotFound</Code><Message>gone</Message></Error></Errors></ErrorResponse>`))
			return
		}
		w.Write([]byte(`<TerminateInstancesResponse><instancesSet><item><instanceId>i-1</instanceId></item></instancesSet></TerminateInstancesResponse>`))
	})
	if err := c.Teardown(context.Background(), compute.VMRef{ProviderID: "i-1"}); err != nil {
		t.Fatalf("Teardown: %v", err)
	}
	notFound = true
	if err := c.Teardown(context.Background(), compute.VMRef{ProviderID: "i-1"}); err != nil {
		t.Fatalf("Teardown (already gone) must be idempotent, got: %v", err)
	}
}

func TestListOrphansFiltersAndPaginates(t *testing.T) {
	calls := 0
	c := testCompute(t, func(w http.ResponseWriter, r *http.Request) {
		f := signedForm(t, r)
		if f.Get("Action") != "DescribeInstances" {
			t.Errorf("action = %q", f.Get("Action"))
		}
		if f.Get("Filter.1.Name") != "tag:solti_managed" || f.Get("Filter.1.Value.1") != "true" {
			t.Fatalf("server-side managed-tag filter missing: %v", f)
		}
		calls++
		if calls == 1 {
			w.Write([]byte(`<DescribeInstancesResponse><reservationSet><item><instancesSet><item><instanceId>i-orphan</instanceId><tagSet><item><key>solti_managed</key><value>true</value></item><item><key>solti_session</key><value>sess-orphan</value></item></tagSet><placement><availabilityZone>us-east-1b</availabilityZone></placement></item><item><instanceId>i-foreign</instanceId><tagSet><item><key>solti_managed</key><value>true</value></item><item><key>solti_session</key><value>other-session</value></item></tagSet></item></instancesSet></item></reservationSet><nextToken>page2</nextToken></DescribeInstancesResponse>`))
			return
		}
		if f.Get("NextToken") != "page2" {
			t.Fatalf("pagination token missing: %v", f)
		}
		w.Write([]byte(`<DescribeInstancesResponse><reservationSet></reservationSet></DescribeInstancesResponse>`))
	})
	refs, err := c.ListOrphans(context.Background(), map[string]string{"solti_session": "sess-orphan"})
	if err != nil {
		t.Fatalf("ListOrphans: %v", err)
	}
	if calls != 2 {
		t.Fatalf("calls = %d (pagination not followed)", calls)
	}
	if len(refs) != 1 || refs[0].ProviderID != "i-orphan" || refs[0].Zone != "us-east-1b" {
		t.Fatalf("refs = %+v (foreign-session instance must be re-filtered out)", refs)
	}
}

func TestListZones(t *testing.T) {
	c := testCompute(t, func(w http.ResponseWriter, r *http.Request) {
		f := signedForm(t, r)
		if f.Get("Action") != "DescribeAvailabilityZones" {
			t.Errorf("action = %q", f.Get("Action"))
		}
		w.Write([]byte(`<DescribeAvailabilityZonesResponse><availabilityZoneInfo><item><zoneName>us-east-1a</zoneName><zoneState>available</zoneState></item><item><zoneName>us-east-1b</zoneName><zoneState>available</zoneState></item></availabilityZoneInfo></DescribeAvailabilityZonesResponse>`))
	})
	zones, err := c.ListZones(context.Background(), testRegion)
	if err != nil {
		t.Fatalf("ListZones: %v", err)
	}
	if len(zones) != 2 || zones[0] != "us-east-1a" {
		t.Fatalf("zones = %v", zones)
	}
}

func TestStockImageViaSSM(t *testing.T) {
	c := testCompute(t, func(w http.ResponseWriter, r *http.Request) {
		// SSM speaks the JSON protocol: X-Amz-Target selects the operation
		// and must be a signed header.
		if r.Header.Get("X-Amz-Target") != "AmazonSSM.GetParameter" {
			t.Fatalf("X-Amz-Target = %q", r.Header.Get("X-Amz-Target"))
		}
		if r.Header.Get("Content-Type") != "application/x-amz-json-1.1" {
			t.Fatalf("content-type = %q", r.Header.Get("Content-Type"))
		}
		auth := r.Header.Get("Authorization")
		if !strings.Contains(auth, "/ssm/aws4_request") {
			t.Fatalf("SSM call signed with wrong service scope: %q", auth)
		}
		if !strings.Contains(auth, "x-amz-target") {
			t.Fatalf("X-Amz-Target must be signed: %q", auth)
		}
		var req struct {
			Name           string `json:"Name"`
			WithDecryption bool   `json:"WithDecryption"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		if req.Name != stockAMISSMParam || req.WithDecryption {
			t.Fatalf("GetParameter body = %+v", req)
		}
		w.Write([]byte(`{"Parameter":{"Name":"` + stockAMISSMParam + `","Type":"String","Value":"ami-0ubuntu2404stock"}}`))
	})
	ami, err := c.StockImage(context.Background(), testRegion)
	if err != nil {
		t.Fatalf("StockImage: %v", err)
	}
	if ami != "ami-0ubuntu2404stock" {
		t.Fatalf("ami = %q", ami)
	}
}

func TestBakerPackerArgs(t *testing.T) {
	b := &Baker{
		Compute: testCompute(t, func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(`{"Parameter":{"Name":"param","Value":"ami-stock"}}`))
		}),
		RunPacker: func(_ context.Context, args []string) error { return nil },
		PackerArgs: func(region, family, sourceAMI string, vars map[string]string) []string {
			return []string{"packer", "build", "-var", "region=" + region, "-var", "source_ami=" + sourceAMI, "deploy/packer/aws.pkr.hcl"}
		},
	}
	ref, err := b.Bake(context.Background(), compute.BakeRequest{Region: testRegion, Family: "solti-worker-9", Vars: map[string]string{}})
	if err != nil {
		t.Fatalf("Bake: %v", err)
	}
	stock, _ := b.StockImage(context.Background(), testRegion)
	_ = stock
	if ref == "" {
		t.Fatal("empty bake ref")
	}
}

func TestQueryErrorMapsNotFound(t *testing.T) {
	err := queryError("DescribeInstances", 400, []byte(`<ErrorResponse><Errors><Error><Code>InvalidInstanceID.NotFound</Code><Message>nope</Message></Error></Errors></ErrorResponse>`))
	if !strings.Contains(err.Error(), "vm not found") {
		t.Fatalf("err = %v", err)
	}
	err = queryError("RunInstances", 403, []byte(`<ErrorResponse><Errors><Error><Code>UnauthorizedOperation</Code><Message>denied</Message></Error></Errors></ErrorResponse>`))
	if !strings.Contains(err.Error(), "provider unavailable") || !strings.Contains(err.Error(), "UnauthorizedOperation") {
		t.Fatalf("err = %v", err)
	}
}

// --- small helpers to keep the tests readable ---

func base64Decode(s string) ([]byte, error) {
	return base64.StdEncoding.DecodeString(s)
}
