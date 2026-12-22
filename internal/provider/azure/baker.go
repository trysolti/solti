// ImageBaker for Azure (solti-oss spec §7.4): `packer build` against
// deploy/packer/azure.pkr.hcl (Azure CLI auth path — no stored keys;
// the build VM's temporary NIC reaches the deployment subnet, no public
// SSH port) and the Canonical stock URN.
package azure

import (
	"context"
	"fmt"
	"os"
	"os/exec"

	"github.com/solti-oss/solti/internal/provider/compute"
)

// Baker implements compute.ImageBaker for Azure.
type Baker struct {
	// PackerArgs produces the packer invocation (injectable for tests).
	PackerArgs func(resourceGroup, region, family string, vars map[string]string) []string
	// RunPacker executes the packer binary; nil uses execPacker.
	RunPacker func(ctx context.Context, args []string) error
}

// Name of the backing cloud.
func (b *Baker) Name() compute.ProviderName { return compute.Azure }

// StockImage resolves the Ubuntu 24.04 image ref (§7.4): the Canonical
// server URN is region-independent in ARM.
func (b *Baker) StockImage(_ context.Context, _ string) (string, error) {
	return stockImageURN, nil
}

// Bake runs `packer build` with the deployment's resource group/region
// (never hard-coded). Auth flows through the operator's `az login` /
// managed identity (packer's azure-arm builder reads it natively).
func (b *Baker) Bake(ctx context.Context, req compute.BakeRequest) (string, error) {
	family := req.Family
	if family == "" {
		family = "solti-worker-1"
	}
	rg := req.ProjectID
	if rg == "" {
		return "", fmt.Errorf("azure bake: resource group is required (deployment.project_id)")
	}
	argsFn := b.PackerArgs
	if argsFn == nil {
		argsFn = defaultPackerArgs
	}
	args := argsFn(rg, req.Region, family, req.Vars)
	run := b.RunPacker
	if run == nil {
		run = execPacker
	}
	if err := run(ctx, args); err != nil {
		return "", fmt.Errorf("azure bake: %w", err)
	}
	return fmt.Sprintf("image:%s", family), nil
}

// defaultPackerArgs assembles `packer build -var ... deploy/packer/azure.pkr.hcl`.
func defaultPackerArgs(resourceGroup, region, family string, extra map[string]string) []string {
	args := []string{"packer", "build"}
	add := func(k, v string) {
		if v != "" {
			args = append(args, "-var", k+"="+v)
		}
	}
	add("resource_group", resourceGroup)
	add("location", region)
	add("image_family", family)
	for k, v := range extra {
		add(k, v)
	}
	return append(args, "deploy/packer/azure.pkr.hcl")
}

// execPacker runs the packer binary with the assembled args, forwarding
// stdout/stderr so the operator sees bake progress.
func execPacker(ctx context.Context, args []string) error {
	bin, err := exec.LookPath(args[0])
	if err != nil {
		return fmt.Errorf("%s not found in PATH (install packer: https://developer.hashicorp.com/packer/downloads): %w", args[0], err)
	}
	cmd := exec.CommandContext(ctx, bin, args[1:]...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Env = os.Environ() // Host-IAM creds flow through the ambient env (az login / MSI), never flags
	return cmd.Run()
}
