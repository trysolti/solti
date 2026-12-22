// Package provider builds the §3.2–3.5 provider implementations from
// the §3.1 deployment config (single cloud, Host-attached IAM — no
// static cloud keys anywhere). Boot-time construction enforces the §3.1
// fail-fast rules (e.g. the scarcity reachability probe).
package provider

import (
	"context"
	"fmt"

	"github.com/solti-oss/solti/internal/config"
	"github.com/solti-oss/solti/internal/provider/compute"
	"github.com/solti-oss/solti/internal/provider/gcp"
	"github.com/solti-oss/solti/internal/provider/registry"
	"github.com/solti-oss/solti/internal/provider/router"
	"github.com/solti-oss/solti/internal/provider/storage"
)

// Compute builds the single-cloud ComputeProvider (§3.2). aws/azure are
// contract-test placeholders (G-PROV: gcp live; aws/azure via fakes).
func Compute(cfg *config.Config) (compute.ComputeProvider, error) {
	switch cfg.Deployment.Cloud {
	case "gcp":
		return gcp.NewCompute(cfg.Deployment.ProjectID)
	case "aws", "azure":
		return compute.NewNotImplemented(compute.ProviderName(cfg.Deployment.Cloud)), nil
	default:
		return nil, fmt.Errorf("provider: deployment.cloud is required to build the ComputeProvider")
	}
}

// Storage builds the external StorageProvider (§3.3); builtin returns
// nil (the bundled MinIO is wired by compose/helm in W4 packaging — the
// API bundle simply omits workspace URLs).
func Storage(cfg *config.Config) (storage.StorageProvider, error) {
	switch cfg.Storage.Provider {
	case "builtin", "":
		return nil, nil
	case "gcs":
		return gcp.NewStorage(cfg.Deployment.ProjectID, cfg.Storage.Prefix)
	case "s3", "azblob", "s3compat":
		return nil, fmt.Errorf("provider: storage.provider %q lands with the W4 packaging pass (builtin works today)", cfg.Storage.Provider)
	default:
		return nil, fmt.Errorf("provider: unknown storage.provider %q", cfg.Storage.Provider)
	}
}

// Registry builds the external RegistryProvider (§3.4); builtin returns
// nil (the bundled registry:2 proxy is W4 packaging scope).
func Registry(cfg *config.Config) (registry.RegistryProvider, error) {
	switch cfg.Registry.Provider {
	case "builtin", "":
		return nil, nil
	case "gar":
		return gcp.NewRegistry(cfg.Deployment.ProjectID, cfg.Deployment.Region, cfg.Registry.Repository)
	case "ecr", "acr", "oci":
		return nil, fmt.Errorf("provider: registry.provider %q lands with the W4 packaging pass (builtin works today)", cfg.Registry.Provider)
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
	case "aws", "azure":
		return nil, fmt.Errorf("provider: bake-image for %s lands with its provider pass", cfg.Deployment.Cloud)
	default:
		return nil, fmt.Errorf("provider: deployment.cloud is required to build the ImageBaker")
	}
}
