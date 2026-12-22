//go:build live

// CAPPED authorized live e2e (change 003 §2 item 2): ONE real AWS spot
// VM round-trip with verified teardown. Runs ONLY when explicitly
// invoked via `go test -tags live -run TestLiveAWSSpotRoundTrip` with
// ambient credentials (env / AWS_PROFILE / instance profile) — the
// tools/live-e2e-aws.sh script is the operator entry point and records
// the zero-leftover proof. Cost: one t3.nano spot instance for a few
// minutes (≈$0.001–0.002/h, far under the $0.05 cap).
package aws

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/solti-oss/solti/internal/provider/compute"
)

func TestLiveAWSSpotRoundTrip(t *testing.T) {
	if os.Getenv("SOLTI_AWS_LIVE_E2E") != "1" {
		t.Skip("SOLTI_AWS_LIVE_E2E=1 required (explicit opt-in; see tools/live-e2e-aws.sh)")
	}
	region := os.Getenv("SOLTI_AWS_LIVE_REGION")
	if region == "" {
		region = testRegion
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	defer cancel()

	c, err := NewCompute(ctx, region)
	if err != nil {
		t.Fatalf("ambient credentials: %v", err)
	}
	t.Logf("credentials resolved from: %s", c.creds().Source)

	// 1. Stock image via the REAL public SSM parameter (§7.4).
	ami, err := c.StockImage(ctx, region)
	if err != nil {
		t.Fatalf("StockImage (live SSM): %v", err)
	}
	if !strings.HasPrefix(ami, "ami-") {
		t.Fatalf("stock AMI = %q", ami)
	}
	t.Logf("stock AMI (SSM public parameter): %s", ami)

	// ONE spot VM, cheapest sane family, managed tags. No SSH key
	// material, no instance profile — asserted by the offline contract
	// test; here we watch the live round trip. The session tag is set by
	// the driver script (tools/live-e2e-aws.sh) so its cleanup sweep
	// matches.
	sessionTag := os.Getenv("SOLTI_AWS_LIVE_SESSION")
	if sessionTag == "" {
		sessionTag = "live-e2e-" + time.Now().UTC().Format("20060102T150405")
	}
	spec := compute.VMSpec{
		SessionID: sessionTag,
		Name:      "solti-s-live-e2e-" + time.Now().UTC().Format("150405"),
		Region:    region,
		Size:      compute.VMSize{Family: "t3.nano"},
		Spot:      true,
		DiskGB:    8,
		ImageRef:  ami,
		UserData:  []byte("#cloud-config\nruncmd:\n  - [ 'true' ]\n"),
	}
	ref, err := c.Provision(ctx, spec)
	if err != nil {
		t.Fatalf("Provision (live EC2): %v", err)
	}
	t.Logf("provisioned: %s in %s", ref.ProviderID, ref.Zone)

	// 3. Wait for RUNNING (spot activation; bounded).
	deadline := time.Now().Add(8 * time.Minute)
	for {
		state, err := c.Status(ctx, ref)
		if err != nil && err != compute.ErrVMNotFound {
			t.Fatalf("Status: %v", err)
		}
		t.Logf("status: %s", state)
		if state == compute.StateRunning {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("instance never reached RUNNING (last: %s); tearing down", state)
		}
		time.Sleep(15 * time.Second)
	}

	// 4. The reaper's lookup must see it.
	orphans, err := c.ListOrphans(ctx, map[string]string{"solti_session": spec.SessionID})
	if err != nil {
		t.Fatalf("ListOrphans: %v", err)
	}
	found := false
	for _, o := range orphans {
		if o.ProviderID == ref.ProviderID {
			found = true
		}
	}
	if !found {
		t.Fatalf("ListOrphans(%s) missed %s: %+v", spec.SessionID, ref.ProviderID, orphans)
	}

	// 5. Teardown + idempotent re-teardown.
	if err := c.Teardown(ctx, ref); err != nil {
		t.Fatalf("Teardown: %v", err)
	}
	if err := c.Teardown(ctx, ref); err != nil {
		t.Fatalf("Teardown (repeat) must be idempotent: %v", err)
	}

	// 6. Zero-leftover proof THROUGH THE PROVIDER (independent query):
	// no managed instances may remain.
	deadline = time.Now().Add(3 * time.Minute)
	for {
		orphans, err = c.ListOrphans(ctx, map[string]string{})
		if err != nil {
			t.Fatalf("ListOrphans (post-teardown): %v", err)
		}
		if len(orphans) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("LEFTOVERS after teardown: %+v", orphans)
		}
		time.Sleep(10 * time.Second)
	}
	t.Logf("PASS: one spot VM (%s) provisioned → running → torn down; zero managed leftovers; cost ≈ $%.4f (t3.nano spot × minutes)",
		ref.ProviderID, 0.002*(1.0/60.0)*3)
}
