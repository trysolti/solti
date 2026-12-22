package solticli

// `solti bake-image` (solti-oss spec §7.4): a 1-command Packer bake
// running deploy/packer/<cloud>.pkr.hcl with Host-IAM credentials (the
// ambient ADC / instance-profile / managed-identity environment — no
// stored cloud keys), producing image family solti-worker-<semver> in
// the USER'S OWN cloud account. The project/region come from the §3.1
// config — never hard-coded.

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/solti-oss/solti/internal/config"
	"github.com/solti-oss/solti/internal/provider"
	"github.com/solti-oss/solti/internal/provider/compute"
)

// BakeImageOptions is the parsed `solti bake-image` invocation.
type BakeImageOptions struct {
	Cloud  string
	Region string
	Config string
	Family string
	Pin    bool
	Vars   map[string]string
}

// ParseBakeImageArgs parses the subcommand args.
func ParseBakeImageArgs(args []string) (*BakeImageOptions, error) {
	opts := &BakeImageOptions{Vars: map[string]string{}}
	fs := flag.NewFlagSet("bake-image", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.StringVar(&opts.Cloud, "cloud", "", "target cloud: gcp | aws | azure (default: deployment.cloud)")
	fs.StringVar(&opts.Region, "region", "", "bake region (default: deployment.region)")
	fs.StringVar(&opts.Config, "config", os.Getenv("SOLTI_CONFIG"), "path to config.yaml")
	fs.StringVar(&opts.Family, "family", "solti-worker-1", "image family to produce (§7.4: solti-worker-<semver>)")
	fs.BoolVar(&opts.Pin, "pin", false, "record the produced image ref for this machine")
	var varList multiFlag
	fs.Var(&varList, "var", "key=val packer var (repeatable)")
	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	opts.Vars = map[string]string{}
	for _, v := range varList {
		k, val, ok := strings.Cut(v, "=")
		if !ok {
			return nil, fmt.Errorf("bake-image: --var must be key=val, got %q", v)
		}
		opts.Vars[k] = val
	}
	return opts, nil
}

// multiFlag collects repeated string flags.
type multiFlag []string

func (m *multiFlag) String() string { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error {
	*m = append(*m, v)
	return nil
}

// RunBakeImage resolves the §3.1 config (cloud/region/project defaults)
// and executes the bake via the cloud's ImageBaker (§7.4).
func RunBakeImage(ctx context.Context, opts *BakeImageOptions) (string, error) {
	cfg, err := config.Load(opts.Config)
	if err != nil {
		return "", err
	}
	if opts.Cloud == "" {
		opts.Cloud = cfg.Deployment.Cloud
	}
	if opts.Region == "" {
		opts.Region = cfg.Deployment.Region
	}
	if opts.Cloud == "" || opts.Region == "" {
		return "", errors.New("bake-image: --cloud and --region are required (or set deployment.cloud/region in config)")
	}
	// The project id MUST come from config (parameterized packer var) —
	// never hard-coded in templates or CLI.
	if cfg.Deployment.ProjectID == "" {
		return "", errors.New("bake-image: deployment.project_id is required (parameterized bake)")
	}
	baker, err := provider.Baker(cfg)
	if err != nil {
		return "", err
	}
	vars := opts.Vars
	if opts.Family != "" && vars["image_family"] == "" {
		vars["image_family"] = opts.Family
	}
	ref, err := baker.Bake(ctx, compute.BakeRequest{
		Region:    opts.Region,
		ProjectID: cfg.Deployment.ProjectID,
		Family:    opts.Family,
		Vars:      vars,
	})
	if err != nil {
		return "", err
	}
	if opts.Pin {
		if err := PinImage(opts.Cloud, opts.Region, opts.Family, ref); err != nil {
			return ref, fmt.Errorf("bake succeeded but pinning failed: %w", err)
		}
	}
	return ref, nil
}

// PinImage records the produced image ref locally (§7.4 --pin). The
// project-config pin endpoint lands with the W5 session/API pass; the
// local pin file keeps the operator contract stable meanwhile.
func PinImage(cloud, region, family, imageRef string) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	path := filepath.Join(home, ".solti", "image-pin.json")
	doc := map[string]any{
		"cloud": cloud, "region": region, "family": family,
		"image_ref": imageRef, "pinned_at": time.Now().UTC().Format(time.RFC3339),
	}
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return os.WriteFile(path, raw, 0o600)
}
