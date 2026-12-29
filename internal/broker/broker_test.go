package broker

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/solti-oss/solti/internal/secretsbox"
)

// fakeRegistry is a RegistryStore whose values are pre-sealed (§12); it
// records which names were fetched (only-referenced assertion).
type fakeRegistry struct {
	values  map[string]string // name → sealed box
	missing map[string]bool   // names to report absent
	fetched []string
}

func (f *fakeRegistry) Get(_ context.Context, _, name string) (string, time.Time, error) {
	f.fetched = append(f.fetched, name)
	if f.missing[name] {
		return "", time.Time{}, &MissingSecretError{Store: StoreRegistry, Name: name}
	}
	sealed, ok := f.values[name]
	if !ok {
		return "", time.Time{}, &MissingSecretError{Store: StoreRegistry, Name: name}
	}
	return sealed, time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), nil
}

// fakeSource is a SecretSource recording fetches.
type fakeSource struct {
	store   string
	values  map[string][]byte
	fetched []string
}

func (f *fakeSource) Name() string { return f.store }

func (f *fakeSource) Get(_ context.Context, name string) ([]byte, string, error) {
	f.fetched = append(f.fetched, name)
	v, ok := f.values[name]
	if !ok {
		return nil, "", &MissingSecretError{Store: f.store, Name: name}
	}
	return v, "v1", nil
}

// fakeAWS / fakeGCP record mint calls and assert the §7.6 contract.
type fakeAWS struct {
	calls []AssumeRoleRequest
	creds AWSCreds
	err   error
}

func (f *fakeAWS) AssumeRole(_ context.Context, req AssumeRoleRequest) (AWSCreds, error) {
	f.calls = append(f.calls, req)
	if f.err != nil {
		return AWSCreds{}, f.err
	}
	return f.creds, nil
}

type fakeGCP struct {
	calls []AccessTokenRequest
	tok   GCPAccessToken
	err   error
}

func (f *fakeGCP) GenerateAccessToken(_ context.Context, req AccessTokenRequest) (GCPAccessToken, error) {
	f.calls = append(f.calls, req)
	if f.err != nil {
		return GCPAccessToken{}, f.err
	}
	return f.tok, nil
}

func mustSealer(t *testing.T) *secretsbox.Sealer {
	t.Helper()
	s, err := secretsbox.New([]byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatalf("sealer: %v", err)
	}
	return s
}

func sealValue(t *testing.T, sealer *secretsbox.Sealer, plain string) string {
	t.Helper()
	sealed, err := sealer.Seal([]byte(plain))
	if err != nil {
		t.Fatalf("seal: %v", err)
	}
	return sealed
}

func TestResolveInjectsOnlyReferencedAndWritesAudit(t *testing.T) {
	sealer := mustSealer(t)
	reg := &fakeRegistry{values: map[string]string{
		"api_token": sealValue(t, sealer, "tok-plain-123"),
		"unrelated": sealValue(t, sealer, "never-referenced"),
	}}
	vault := &fakeSource{store: StoreVault, values: map[string][]byte{"db-pass": []byte("pg-pass")}}
	b := New()
	b.Sealer = sealer
	b.Registry = reg
	b.Sources = map[string]SecretSource{StoreVault: vault}

	env := map[string]string{
		"API_TOKEN": "${secrets.api_token}",
		"DB_URL":    "postgres://u:${vault:db-pass}@h/db",
		"PLAIN":     "untouched",
	}
	resolved, audit, err := b.Resolve(context.Background(), "proj-1", env)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if resolved["API_TOKEN"] != "tok-plain-123" || resolved["DB_URL"] != "postgres://u:pg-pass@h/db" || resolved["PLAIN"] != "untouched" {
		t.Fatalf("resolved env = %v", resolved)
	}
	// Only-Referenced (G-BROKER): the unreferenced registry secret is
	// NEVER fetched.
	if len(reg.fetched) != 1 || reg.fetched[0] != "api_token" {
		t.Fatalf("registry fetched = %v, want only [api_token]", reg.fetched)
	}
	if len(vault.fetched) != 1 || vault.fetched[0] != "db-pass" {
		t.Fatalf("vault fetched = %v", vault.fetched)
	}
	// Audit: names + versions + digests, never values.
	if len(audit) != 2 {
		t.Fatalf("audit = %v", audit)
	}
	for _, ref := range audit {
		if ref.Kind != "secret" || ref.SHA256 == "" || ref.Version == "" {
			t.Fatalf("audit entry missing fields: %+v", ref)
		}
	}
	if audit[0].Name != "api_token" || audit[0].Store != StoreRegistry {
		t.Fatalf("audit[0] = %+v", audit[0])
	}
	if audit[0].SHA256 != hashHex([]byte("tok-plain-123")) {
		t.Fatalf("audit sha256 does not match the resolved value")
	}
	raw, _ := json.Marshal(audit)
	if strings.Contains(string(raw), "tok-plain-123") || strings.Contains(string(raw), "pg-pass") {
		t.Fatal("credential_refs leaked secret values (§7.6)")
	}
}

func TestResolveMissingRegistrySecretIsNamed(t *testing.T) {
	sealer := mustSealer(t)
	b := New()
	b.Sealer = sealer
	b.Registry = &fakeRegistry{values: map[string]string{}}
	_, _, err := b.Resolve(context.Background(), "p", map[string]string{"X": "${secrets.gone}"})
	var missing *MissingSecretError
	if !errors.As(err, &missing) || missing.Name != "gone" {
		t.Fatalf("err = %v, want MissingSecretError{gone}", err)
	}
}

func TestResolveUnknownStoreFailsClosed(t *testing.T) {
	sealer := mustSealer(t)
	b := New()
	b.Sealer = sealer
	b.Registry = &fakeRegistry{values: map[string]string{}}
	_, _, err := b.Resolve(context.Background(), "p", map[string]string{"X": "${aws_sm:x}"})
	if err == nil || !strings.Contains(err.Error(), "not configured") {
		t.Fatalf("err = %v, want unconfigured-store failure", err)
	}
}

func TestMintAWSAssumeRoleSessionTagsAndClamp(t *testing.T) {
	fake := &fakeAWS{creds: AWSCreds{AccessKeyID: "ASIA-key-id", SecretAccessKey: "secret-access-material", SessionToken: "session-token-material",
		Expiration: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}}
	b := New()
	b.Mode = ModeHostIAM
	b.Cloud = "aws"
	b.AWSRoleARN = "arn:aws:iam::123:role/solti-runs"
	b.AWS = fake

	// Duration clamped UP to the STS minimum (900s).
	env, audit, err := b.Mint(context.Background(), "sess-1", "", 60*time.Second)
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	if len(fake.calls) != 1 {
		t.Fatalf("calls = %d", len(fake.calls))
	}
	call := fake.calls[0]
	// G-BROKER: session tags incl. solti:session_id.
	if call.Tags["solti:session_id"] != "sess-1" {
		t.Fatalf("session tags = %v", call.Tags)
	}
	if _, hasCron := call.Tags["solti:cron_session_id"]; hasCron {
		t.Fatal("cron tag present on a plain session")
	}
	if call.Duration != 900*time.Second {
		t.Fatalf("duration = %v, want clamped 900s", call.Duration)
	}
	if env["AWS_ACCESS_KEY_ID"] != "ASIA-key-id" || env["AWS_SECRET_ACCESS_KEY"] != "secret-access-material" || env["AWS_SESSION_TOKEN"] != "session-token-material" {
		t.Fatalf("mint env = %v", env)
	}
	if len(audit) != 1 || audit[0].Kind != "aws_sts" || audit[0].Ref != b.AWSRoleARN || audit[0].Expiry == "" {
		t.Fatalf("audit = %v", audit)
	}
	raw, _ := json.Marshal(audit)
	if strings.Contains(string(raw), "secret-access-material") || strings.Contains(string(raw), "session-token-material") {
		t.Fatal("audit leaked minted credential material")
	}
}

func TestMintAWSIncludesCronSessionTag(t *testing.T) {
	fake := &fakeAWS{creds: AWSCreds{AccessKeyID: "ASIA", SecretAccessKey: "sec", SessionToken: "st"}}
	b := New()
	b.Mode = ModeHostIAM
	b.Cloud = "aws"
	b.AWSRoleARN = "arn:aws:iam::123:role/solti-runs"
	b.AWS = fake
	_, _, err := b.Mint(context.Background(), "sess-1", "cron-7", 3600*time.Second)
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	if fake.calls[0].Tags["solti:cron_session_id"] != "cron-7" {
		t.Fatalf("cron session tag missing: %v", fake.calls[0].Tags)
	}
	if fake.calls[0].Duration != 3600*time.Second {
		t.Fatalf("duration = %v, want the template timeout", fake.calls[0].Duration)
	}
}

func TestMintGCPLifetimeClampedTo12h(t *testing.T) {
	fake := &fakeGCP{tok: GCPAccessToken{Token: "ya29.x", Expiry: time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)}}
	b := New()
	b.Mode = ModeHostIAM
	b.Cloud = "gcp"
	b.GCPServiceAccount = "runs@proj.iam.gserviceaccount.com"
	b.GCPScopes = []string{"https://www.googleapis.com/auth/cloud-platform"}
	b.GCP = fake

	env, audit, err := b.Mint(context.Background(), "s", "", 25*time.Hour)
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	if fake.calls[0].Lifetime != 12*time.Hour {
		t.Fatalf("lifetime = %v, want clamped 12h", fake.calls[0].Lifetime)
	}
	if env["GOOGLE_OAUTH_ACCESS_TOKEN"] != "ya29.x" {
		t.Fatalf("mint env = %v", env)
	}
	if len(audit) != 1 || audit[0].Kind != "gcp_token" {
		t.Fatalf("audit = %v", audit)
	}
}

func TestMintAzureIsPassthroughOnly(t *testing.T) {
	b := New()
	b.Mode = ModeHostIAM
	b.Cloud = "azure"
	env, audit, err := b.Mint(context.Background(), "s", "", time.Hour)
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	if len(env) != 0 {
		t.Fatalf("azure must inject nothing, got %v", env)
	}
	if len(audit) != 1 || audit[0].Kind != "azure_passthrough" || audit[0].Ref != "azure:passthrough" {
		t.Fatalf("audit = %v, want azure:passthrough", audit)
	}
}

func TestMintNoopWhenModeNone(t *testing.T) {
	b := New()
	b.Cloud = "aws"
	b.AWS = &fakeAWS{}
	env, audit, err := b.Mint(context.Background(), "s", "", time.Hour)
	if err != nil || len(env) != 0 || len(audit) != 0 {
		t.Fatalf("mode none must be a no-op: env=%v audit=%v err=%v", env, audit, err)
	}
}

func TestMintFailsClosedWithoutMinters(t *testing.T) {
	b := New()
	b.Mode = ModeHostIAM
	b.Cloud = "aws"
	if _, _, err := b.Mint(context.Background(), "s", "", time.Hour); err == nil {
		t.Fatal("host_iam without a minter must fail closed")
	}
}
