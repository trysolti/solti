// ImageBaker for AWS (solti-oss spec §7.4): `packer build` against
// deploy/packer/aws.pkr.hcl with Host-IAM credentials (ambient env /
// instance profile / IRSA — no stored keys; SSM Session Manager is the
// build-VM shell path, no public port 22), and the SSM-parameter stock
// AMI resolution.
package aws

import (
	"context"
	"fmt"
	"os"
	"os/exec"

	"github.com/solti-oss/solti/internal/provider/compute"
)

// Baker implements compute.ImageBaker for AWS.
type Baker struct {
	// Compute resolves the stock AMI (SSM parameter). Nil builds one
	// from ambient credentials on first use.
	Compute *Compute
	// PackerArgs produces the packer invocation (injectable for tests).
	PackerArgs func(region, family, sourceAMI string, vars map[string]string) []string
	// RunPacker executes the packer binary; nil uses execPacker.
	RunPacker func(ctx context.Context, args []string) error
}

// Name of the backing cloud.
func (b *Baker) Name() compute.ProviderName { return compute.AWS }

// StockImage resolves the Ubuntu 24.04 AMI for the region (§7.4).
func (b *Baker) StockImage(ctx context.Context, region string) (string, error) {
	c := b.Compute
	if c == nil {
		var err error
		c, err = NewCompute(ctx, region)
		if err != nil {
			return "", err
		}
	}
	return c.StockImage(ctx, region)
}

// Bake runs `packer build` with the deployment's region and the stock
// AMI as the source (never hard-coded), returning the produced AMI
// name ref. The bake inherits the ambient credentials from the process
// environment (packer's aws builder reads them natively).
func (b *Baker) Bake(ctx context.Context, req compute.BakeRequest) (string, error) {
	family := req.Family
	if family == "" {
		family = "solti-worker-1"
	}
	region := req.Region
	if region == "" {
		return "", fmt.Errorf("aws bake: region is required")
	}
	// Source AMI: explicit var wins; otherwise resolve the stock AMI.
	sourceAMI := req.Vars["source_ami"]
	vars := make(map[string]string, len(req.Vars))
	for k, v := range req.Vars {
		vars[k] = v
	}
	delete(vars, "source_ami")
	if sourceAMI == "" {
		ami, err := b.StockImage(ctx, region)
		if err != nil {
			return "", fmt.Errorf("aws bake: resolve source AMI: %w", err)
		}
		sourceAMI = ami
	}
	argsFn := b.PackerArgs
	if argsFn == nil {
		argsFn = defaultPackerArgs
	}
	args := argsFn(region, family, sourceAMI, vars)
	run := b.RunPacker
	if run == nil {
		run = execPacker
	}
	if err := run(ctx, args); err != nil {
		return "", fmt.Errorf("aws bake: %w", err)
	}
	return fmt.Sprintf("ami:%s", family), nil
}

// defaultPackerArgs assembles `packer build -var ... deploy/packer/aws.pkr.hcl`.
func defaultPackerArgs(region, family, sourceAMI string, extra map[string]string) []string {
	args := []string{"packer", "build"}
	add := func(k, v string) {
		if v != "" {
			args = append(args, "-var", k+"="+v)
		}
	}
	add("region", region)
	add("image_family", family)
	add("source_ami", sourceAMI)
	for k, v := range extra {
		add(k, v)
	}
	return append(args, "deploy/packer/aws.pkr.hcl")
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
	cmd.Env = os.Environ() // Host-IAM creds flow through the ambient env, never flags
	return cmd.Run()
}
