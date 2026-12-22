//go:build integration

// Live S3-compat integration test (solti-oss spec §3.3): the full
// StorageProvider surface — EnsureWorkspace (SigV4 header auth),
// presigned PUT/GET round-trip, DeletePrefix — against the bundled
// object store (rustfs/minio; booted by tools/run-integration.sh,
// which points SOLTI_TEST_STORE_ENDPOINT at it). This pins the SigV4
// canonical bytes (blank line after the headers block) against a real
// server, not just an independent recompute.
package s3compat

import (
	"context"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

func TestLiveS3CompatRoundTrip(t *testing.T) {
	endpoint := os.Getenv("SOLTI_TEST_STORE_ENDPOINT")
	if endpoint == "" {
		t.Skip("SOLTI_TEST_STORE_ENDPOINT not set; run via make test-integration")
	}
	s, err := New(Config{
		Endpoint:  endpoint,
		Bucket:    "solti",
		Prefix:    "solti-workspaces",
		AccessKey: "solti-store-admin",
		SecretKey: "solti-store-secret",
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	loc, err := s.EnsureWorkspace(ctx, "proj-e2e")
	if err != nil {
		t.Fatalf("EnsureWorkspace: %v", err)
	}
	if loc.Bucket != "solti" || !strings.HasPrefix(loc.Prefix, "solti-workspaces/") {
		t.Fatalf("loc = %+v", loc)
	}
	put, err := s.PresignPut(ctx, loc, loc.Prefix+"/workspace.tgz", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest(http.MethodPut, put, strings.NewReader("hello-workspace"))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("presigned PUT = %d", resp.StatusCode)
	}
	get, _ := s.PresignGet(ctx, loc, loc.Prefix+"/workspace.tgz", time.Hour)
	resp, err = http.Get(get)
	if err != nil {
		t.Fatal(err)
	}
	body := make([]byte, 64)
	n, _ := resp.Body.Read(body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(body[:n]) != "hello-workspace" {
		t.Fatalf("presigned GET = %d %q", resp.StatusCode, string(body[:n]))
	}
	if err := s.DeletePrefix(ctx, loc, loc.Prefix+"/"); err != nil {
		t.Fatalf("DeletePrefix: %v", err)
	}
}
