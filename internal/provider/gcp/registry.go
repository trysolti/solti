package gcp

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"

	"github.com/solti-oss/solti/internal/provider/compute"
	"github.com/solti-oss/solti/internal/provider/registry"
)

// Registry is the GAR RegistryProvider (§3.4): image refs resolve to
// {region}-docker.pkg.dev/{project}/{repository}/{image}:{tag}; pull
// credentials are short-lived OAuth2 access tokens from the ambient ADC
// (username "oauth2accesstoken" — the documented GAR docker-login
// pattern). Never static keys.
type Registry struct {
	ProjectID  string
	Region     string
	Repository string // e.g. "solti/sessions" from §3.1 registry.repository
	HTTP       *http.Client
	// TokenSource overrides the ambient ADC (tests inject a fixture).
	TokenSource oauth2.TokenSource
}

// NewRegistry builds the GAR provider with ambient ADC. Project, region
// and repository are validated up front: a missing region once reached
// the VM as a mangled docker login host (live e2e finding).
func NewRegistry(projectID, region, repository string) (*Registry, error) {
	if projectID == "" || region == "" || repository == "" {
		return nil, fmt.Errorf("gar: registry requires project, region and repository (got %q/%q/%q)", projectID, region, repository)
	}
	r := &Registry{ProjectID: projectID, Region: region, Repository: repository}
	creds, err := google.FindDefaultCredentials(context.Background(), scopeCloudPlatform)
	if err != nil {
		return nil, fmt.Errorf("gar: ambient credentials (ADC) unavailable: %w", err)
	}
	if creds.TokenSource == nil {
		return nil, fmt.Errorf("gar: ambient credentials carry no token source")
	}
	r.TokenSource = creds.TokenSource
	r.HTTP = oauthClient(creds.TokenSource)
	return r, nil
}

// Name implements RegistryProvider.
func (r *Registry) Name() string { return "gar" }

// RegistryHost returns the GAR docker endpoint for the region.
func (r *Registry) RegistryHost() string {
	return r.Region + "-docker.pkg.dev"
}

// Resolve returns the fully-qualified image ref (§3.4).
func (r *Registry) Resolve(_ context.Context, projectID, image, tag string) (string, error) {
	project := projectID
	if project == "" {
		project = r.ProjectID
	}
	if project == "" || r.Region == "" || r.Repository == "" || image == "" {
		return "", fmt.Errorf("gar: resolve requires project, region, repository and image (got %q/%q/%q/%q)", project, r.Region, r.Repository, image)
	}
	if tag == "" {
		tag = "latest"
	}
	return fmt.Sprintf("%s/%s/%s/%s:%s", r.RegistryHost(), project, strings.Trim(r.Repository, "/"), strings.Trim(image, "/"), tag), nil
}

// PullCredentials returns short-lived (≤60m, §3.4) pull credentials: an
// ambient-ADC access token usable as the docker password.
func (r *Registry) PullCredentials(ctx context.Context, _ string) (registry.RegistryCreds, error) {
	// An access token with the cloud-platform scope is accepted by GAR as
	// the docker password (username "oauth2accesstoken").
	tok, err := r.pullAccessToken(ctx)
	if err != nil {
		return registry.RegistryCreds{}, err
	}
	expires := tok.expiry
	if expires.IsZero() || expires.After(time.Now().Add(registry.PullCredsTTL)) {
		expires = time.Now().Add(registry.PullCredsTTL)
	}
	return registry.RegistryCreds{
		Username:  "oauth2accesstoken",
		Password:  tok.access,
		ExpiresAt: expires,
		Registry:  r.RegistryHost(),
	}, nil
}

// oauthToken carries the minted access token + its expiry.
type mintedToken = struct {
	access string
	expiry time.Time
}

func (r *Registry) pullAccessToken(ctx context.Context) (mintedToken, error) {
	ts := r.TokenSource
	if ts == nil {
		creds, err := google.FindDefaultCredentials(ctx, scopeCloudPlatform)
		if err != nil {
			return mintedToken{}, fmt.Errorf("gar: ambient credentials unavailable: %w", err)
		}
		ts = creds.TokenSource
	}
	tok, err := ts.Token()
	if err != nil {
		return mintedToken{}, fmt.Errorf("gar: mint pull token: %w", err)
	}
	if tok.AccessToken == "" {
		return mintedToken{}, fmt.Errorf("gar: mint pull token: empty access token")
	}
	return mintedToken{access: tok.AccessToken, expiry: tok.Expiry}, nil
}

// Baker implements compute.ImageBaker for GCP (§7.4). Bake shells out to
// packer with Host-IAM credentials (ambient ADC; no stored cloud keys)
// against deploy/packer/gcp.pkr.hcl; StockImage resolves the zero-bake
// Ubuntu 24.04 ref (§7.4).
type Baker struct {
	ProjectID string
	// PackerArgs produces the packer invocation (injectable for tests).
	PackerArgs func(projectID, region, family string, vars map[string]string) []string
	// RunPacker executes the packer binary; nil uses execPacker.
	RunPacker func(ctx context.Context, args []string) error
}

// Name of the backing cloud.
func (b *Baker) Name() compute.ProviderName { return compute.GCP }

// StockImage resolves the stock Ubuntu 24.04 image ref (§7.4).
func (b *Baker) StockImage(_ context.Context, _ string) (string, error) {
	return StockImageRef, nil
}

// Bake runs `packer build` with the deployment's project/region (never
// hard-coded) and returns the produced image family ref.
func (b *Baker) Bake(ctx context.Context, req compute.BakeRequest) (string, error) {
	family := req.Family
	if family == "" {
		family = "solti-worker-1"
	}
	project := req.ProjectID
	if project == "" {
		project = b.ProjectID
	}
	argsFn := b.PackerArgs
	if argsFn == nil {
		argsFn = defaultPackerArgs
	}
	args := argsFn(project, req.Region, family, req.Vars)
	run := b.RunPacker
	if run == nil {
		run = execPacker
	}
	if err := run(ctx, args); err != nil {
		return "", fmt.Errorf("gcp bake: %w", err)
	}
	return fmt.Sprintf("projects/%s/global/images/family/%s", project, family), nil
}

// defaultPackerArgs assembles `packer build -var ... deploy/packer/gcp.pkr.hcl`.
func defaultPackerArgs(projectID, region, family string, extra map[string]string) []string {
	args := []string{"packer", "build"}
	add := func(k, v string) {
		if v != "" {
			args = append(args, "-var", k+"="+v)
		}
	}
	add("project", projectID)
	add("region", region)
	add("image_family", family)
	for k, v := range extra {
		add(k, v)
	}
	return append(args, "deploy/packer/gcp.pkr.hcl")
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
	cmd.Env = os.Environ() // Host-IAM creds flow through the ambient env (ADC), never flags
	return cmd.Run()
}
