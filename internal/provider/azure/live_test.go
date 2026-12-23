//go:build live

// CAPPED authorized live e2e (change 003 follow-up): ONE real Azure
// spot VM round-trip with verified teardown. Runs ONLY when explicitly
// invoked via `go test -tags live -run TestLiveAzureSpotRoundTrip`
// (tools/live-e2e-azure.sh is the operator entry point and records the
// zero-leftover proof). Credentials: the scarcity-crawler service
// principal via the standard AZURE_* env vars (Contributor + Network
// Contributor scoped to the dedicated scarcity-e2e-rg ONLY — the SP
// stays Reader at subscription scope). Cost: ONE Standard_B2ats_v2
// spot VM for a few minutes (≈$0.0105/h in koreacentral — far under
// the $0.05 cap).
//
// Bootstrap scope note: the provider has no Azure-specific bootstrap —
// the §7.2 one-time-token payload ships as customData (cloud-init) and
// the VM-side execution (soltivm-init pull, tunnel, heartbeat) is the
// k3d G-VMLOOP proof; this live run asserts the Azure-specific binding
// INPUT instead: Provision must capture the VM's vmId (the Azure IMDS
// metadata id the §7.2 token binding compares against).
package azure

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/solti-oss/solti/internal/provider/compute"
)

func TestLiveAzureSpotRoundTrip(t *testing.T) {
	if os.Getenv("SOLTI_AZURE_LIVE_E2E") != "1" {
		t.Skip("SOLTI_AZURE_LIVE_E2E=1 required (explicit opt-in; see tools/live-e2e-azure.sh)")
	}
	sub := os.Getenv("AZURE_SUBSCRIPTION_ID")
	rg := os.Getenv("SOLTI_AZURE_LIVE_RG")
	if rg == "" {
		rg = "scarcity-e2e-rg"
	}
	region := os.Getenv("SOLTI_AZURE_LIVE_REGION")
	if region == "" {
		region = "koreacentral"
	}
	subnet := os.Getenv("SOLTI_AZURE_LIVE_SUBNET")
	if subnet == "" {
		t.Fatal("SOLTI_AZURE_LIVE_SUBNET required (full subnet resource id in the e2e RG)")
	}
	size := os.Getenv("SOLTI_AZURE_LIVE_SIZE")
	if size == "" {
		size = "Standard_B2ats_v2"
	}
	rate := 0.01053 // $/h, Standard_B2ats_v2 spot, koreacentral (retail API 2026-12-23)
	if v := os.Getenv("SOLTI_AZURE_LIVE_SPOT_RATE"); v != "" {
		if _, err := fmt.Sscanf(v, "%f", &rate); err != nil {
			t.Fatalf("SOLTI_AZURE_LIVE_SPOT_RATE=%q: %v", v, err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute) // < the `go test -timeout` (wrapper: 20m) so failures tear down gracefully
	defer cancel()

	c, err := NewCompute(sub, rg, region, subnet)
	if err != nil {
		t.Fatalf("NewCompute: %v", err)
	}
	c.PollLog = os.Stderr // per-poll async status in the live log

	// 1. Stock zero-bake image URN (§7.4) — Canonical Ubuntu 24.04 LTS.
	if !strings.Contains(stockImageURN, "ubuntu-24") {
		t.Fatalf("stock image URN = %q", stockImageURN)
	}
	t.Logf("stock image: %s", stockImageURN)

	// ONE spot VM, cheapest B-series v2 with capacity, managed tags,
	// NO SSH keys / password auth / public IP / managed identity (the
	// offline contract test asserts the request shape; here we watch the
	// live round trip). The session tag is set by the driver script
	// (tools/live-e2e-azure.sh) so its cleanup sweep matches.
	sessionTag := os.Getenv("SOLTI_AZURE_LIVE_SESSION")
	if sessionTag == "" {
		sessionTag = "live-e2e-" + time.Now().UTC().Format("20060102T150405")
	}
	spec := compute.VMSpec{
		SessionID: sessionTag,
		Name:      "solti-s-live-az-" + time.Now().UTC().Format("150405"),
		Region:    region,
		Size:      compute.VMSize{Family: size, VCPU: 2, MemGB: 1},
		Spot:      true,
		DiskGB:    30,
		ImageRef:  stockImageURN,
		UserData:  []byte("#cloud-config\nruncmd:\n  - [ 'true' ]\n"),
	}
	ref, err := c.Provision(ctx, spec)
	if err != nil {
		t.Fatalf("Provision (live ARM): %v", err)
	}
	t.Cleanup(func() {
		if err := c.Teardown(context.Background(), ref); err != nil {
			t.Logf("cleanup teardown: %v", err)
		}
	})
	t.Logf("provisioned: %s in %s", ref.ProviderID, ref.Region)

	// 2. §7.2 binding input: the VM's vmId (Azure IMDS metadata id) must
	// have been captured at provision time.
	if ref.MetadataID == "" {
		t.Fatalf("Provision returned empty MetadataID (vmId) — §7.2 binding input missing")
	}
	t.Logf("vmId (metadata binding id): %s", ref.MetadataID)

	// 3. Wait for RUNNING (spot activation; bounded).
	deadline := time.Now().Add(9 * time.Minute)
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
			t.Fatalf("VM never reached RUNNING (last: %s); tearing down", state)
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
	// no managed VMs may remain.
	deadline = time.Now().Add(4 * time.Minute)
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
	t.Logf("PASS: one spot VM (%s) provisioned → running → torn down; zero managed leftovers; cost ≈ $%.4f (%s spot × minutes)",
		ref.ProviderID, rate*(1.0/60.0)*6, size)
}
