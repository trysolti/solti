// Package provider builds the §3.2–3.5 provider implementations from
// the §3.1 deployment config (single cloud, Host-attached IAM — no
// static cloud keys anywhere). Boot-time construction enforces the §3.1
// fail-fast rules (e.g. the scarcity reachability probe).
package provider

import (
	"context"
	"fmt"
	"os"

	"github.com/solti-oss/solti/internal/config"
	"github.com/solti-oss/solti/internal/provider/aws"
	"github.com/solti-oss/solti/internal/provider/azure"
	"github.com/solti-oss/solti/internal/provider/compute"
	"github.com/solti-oss/solti/internal/provider/gcp"
	"github.com/solti-oss/solti/internal/provider/oci"
	"github.com/solti-oss/solti/internal/provider/registry"
	"github.com/solti-oss/solti/internal/provider/router"
	"github.com/solti-oss/solti/internal/provider/s3compat"
	"github.com/solti-oss/solti/internal/provider/storage"
)

// StorageDeps carries the builtin-stack secrets (compose `.env` /
// Helm-generated; read from envs in main, never stored in config).
type StorageDeps struct {
	AccessKey string
	SecretKey string
}

// RegistryDeps carries the builtin-registry public URL + generated
// pull credentials (same rules as StorageDeps).
type RegistryDeps struct {
	PublicURL string
	Username  string
	Password  string
}

// Compute builds the single-cloud ComputeProvider (§3.2). aws/azure
// are real implementations over ambient host identity (EC2 Query API /
// ARM REST; decision B-3 — no stored cloud keys). "fake" selects the
// scriptable FakeProvider — e2e/test deployments only (the k3s G-PACK
// harness runs it; never a production cloud).
func Compute(cfg *config.Config) (compute.ComputeProvider, error) {
	switch cfg.Deployment.Cloud {
	case "gcp":
		return gcp.NewCompute(cfg.Deployment.ProjectID)
	case "aws":
		return aws.NewCompute(context.Background(), cfg.Deployment.Region)
	case "azure":
		return azure.NewCompute(cfg.Deployment.ProjectID, cfg.Deployment.VM.AzureResourceGroup, cfg.Deployment.Region, cfg.Deployment.VM.SubnetID)
	case "fake":
		fp := compute.NewFakeProvider(compute.ProviderName("fake"))
		// E2e fake-VM hook (fake-VM agent loop): SOLTI_FAKE_SINK_URL makes
		// every provision deliver its user-data to the harness's capture
		// sink. Never set in production deployments.
		fp.SinkURL = os.Getenv("SOLTI_FAKE_SINK_URL")
		return fp, nil
	default:
		return nil, fmt.Errorf("provider: deployment.cloud is required to build the ComputeProvider")
	}
}

// Storage builds the StorageProvider (§3.3). builtin = the bundled
// MinIO exposed as s3compat: when storage.endpoint is configured (the
// compose/helm default) it returns a live provider; without an
// endpoint (bare dev runs) it returns nil and the §7.2 bundle simply
// omits workspace URLs — matching W3 behavior. endpoint without
// credentials is a packaging misconfiguration and fails boot.
func Storage(cfg *config.Config, deps StorageDeps) (storage.StorageProvider, error) {
	switch cfg.Storage.Provider {
	case "builtin", "":
		if cfg.Storage.Endpoint == "" {
			return nil, nil
		}
		if deps.AccessKey == "" || deps.SecretKey == "" {
			return nil, fmt.Errorf("provider: builtin storage endpoint %q requires SOLTI_STORAGE_ACCESS_KEY / SOLTI_STORAGE_SECRET_KEY", cfg.Storage.Endpoint)
		}
		return s3compat.New(s3compat.Config{
			Endpoint:  cfg.Storage.Endpoint,
			Bucket:    cfg.Storage.Bucket,
			Prefix:    cfg.Storage.Prefix,
			AccessKey: deps.AccessKey,
			SecretKey: deps.SecretKey,
			Region:    cfg.Deployment.Region,
		})
	case "gcs":
		return gcp.NewStorage(cfg.Deployment.ProjectID, cfg.Storage.Prefix)
	case "s3":
		// Native AWS S3 (§3.3): virtual-host addressing against the
		// regional endpoint, ambient credentials (env / shared config /
		// IRSA / instance profile — never static stored keys), session
		// tokens signed as X-Amz-Security-Token.
		creds, err := aws.ResolveCredentials(context.Background())
		if err != nil {
			return nil, fmt.Errorf("provider: s3 storage requires ambient AWS credentials: %w", err)
		}
		endpoint := cfg.Storage.Endpoint
		if endpoint == "" {
			region := cfg.Deployment.Region
			if region == "" {
				region = "us-east-1"
			}
			endpoint = fmt.Sprintf("https://s3.%s.amazonaws.com", region)
		}
		return s3compat.New(s3compat.Config{
			Endpoint:     endpoint,
			Bucket:       cfg.Storage.Bucket,
			Prefix:       cfg.Storage.Prefix,
			AccessKey:    creds.AccessKeyID,
			SecretKey:    creds.SecretKey,
			SessionToken: creds.SessionToken,
			VirtualHost:  true,
			Region:       cfg.Deployment.Region,
		})
	case "azblob":
		return azure.NewStorage(cfg.Storage.Endpoint, cfg.Storage.Bucket, cfg.Storage.Prefix, azure.NewTokenProvider())
	case "s3compat":
		if deps.AccessKey == "" || deps.SecretKey == "" {
			return nil, fmt.Errorf("provider: external s3compat storage requires SOLTI_STORAGE_ACCESS_KEY / SOLTI_STORAGE_SECRET_KEY")
		}
		return s3compat.New(s3compat.Config{
			Endpoint:  cfg.Storage.Endpoint,
			Bucket:    cfg.Storage.Bucket,
			Prefix:    cfg.Storage.Prefix,
			AccessKey: deps.AccessKey,
			SecretKey: deps.SecretKey,
			Region:    cfg.Deployment.Region,
		})
	default:
		return nil, fmt.Errorf("provider: unknown storage.provider %q", cfg.Storage.Provider)
	}
}

// Registry builds the RegistryProvider (§3.4). builtin = the bundled
// registry:2 pulled through the API's own /v2/ domain: configured only
// when server.public_url AND the generated pull credentials are set
// (compose/helm do both); otherwise nil (bundle omits pull creds).
// Partial configuration fails boot. The /v2/ proxy handler itself is
// wired by main (see api/internal/server WithRegistryProxy).
func Registry(cfg *config.Config, deps RegistryDeps) (registry.RegistryProvider, error) {
	switch cfg.Registry.Provider {
	case "builtin", "":
		if deps.PublicURL == "" && deps.Username == "" && deps.Password == "" {
			return nil, nil
		}
		if deps.PublicURL == "" || deps.Username == "" || deps.Password == "" {
			return nil, fmt.Errorf("provider: builtin registry requires server.public_url, SOLTI_REGISTRY_USERNAME and SOLTI_REGISTRY_PASSWORD (or unset all three for a no-registry dev run)")
		}
		return oci.New(deps.PublicURL, deps.Username, deps.Password)
	case "gar":
		return gcp.NewRegistry(cfg.Deployment.ProjectID, cfg.Deployment.Region, cfg.Registry.Repository)
	case "ecr", "acr", "oci":
		return nil, fmt.Errorf("provider: registry.provider %q requires its native provider pass (use builtin today)", cfg.Registry.Provider)
	default:
		return nil, fmt.Errorf("provider: unknown registry.provider %q", cfg.Registry.Provider)
	}
}

// Router builds the §3.5 PlacementRouter (fixed_region_spot default; the
// scarcity branch probes reachability at boot per §3.1).
func Router(ctx context.Context, cfg *config.Config, prov compute.ComputeProvider) (router.PlacementRouter, error) {
	return router.FromConfig(ctx, cfg, prov)
}

// Baker builds the ImageBaker for the deployment cloud (§7.4).
func Baker(cfg *config.Config) (compute.ImageBaker, error) {
	switch cfg.Deployment.Cloud {
	case "gcp":
		return &gcp.Baker{ProjectID: cfg.Deployment.ProjectID}, nil
	case "aws":
		return &aws.Baker{}, nil
	case "azure":
		return &azure.Baker{}, nil
	case "fake":
		return compute.FakeBaker{}, nil // stock-image resolution faked (G-PACK harness)
	default:
		return nil, fmt.Errorf("provider: deployment.cloud is required to build the ImageBaker")
	}
}
