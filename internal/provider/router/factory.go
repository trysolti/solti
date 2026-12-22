package router

import (
	"context"
	"fmt"

	"github.com/solti-oss/solti/internal/config"
	"github.com/solti-oss/solti/internal/provider/compute"
)

// FromConfig builds the §3.5 PlacementRouter for the deployment. The
// scarcity branch enforces the §3.1 boot fail-fast rule here: the
// endpoint must be reachable and the sk_ key env resolvable at boot.
func FromConfig(ctx context.Context, cfg *config.Config, prov compute.ComputeProvider) (PlacementRouter, error) {
	switch cfg.Router.Kind {
	case "", config.RouterKindFixedRegionSpot:
		return NewFixedRegionSpotRouter(
			compute.ProviderName(cfg.Deployment.Cloud),
			cfg.Deployment.Region,
			cfg.Deployment.VM.SpotEnabled(),
			prov,
		), nil
	case config.RouterKindScarcity:
		if cfg.Deployment.Cloud == "" {
			return nil, fmt.Errorf("router: scarcity_intra_cloud requires deployment.cloud")
		}
		key, err := cfg.ScarcityAPIKey()
		if err != nil {
			return nil, err
		}
		client := NewScarcityClient(cfg.Router.Scarcity.BaseURL, key)
		if err := client.Ping(ctx); err != nil {
			return nil, fmt.Errorf("router: scarcity endpoint unreachable: %w", err)
		}
		return NewScarcityIntraCloudRouter(
			compute.ProviderName(cfg.Deployment.Cloud),
			cfg.Deployment.Region,
			cfg.Deployment.VM.SpotEnabled(),
			client,
		), nil
	default:
		return nil, fmt.Errorf("router: unknown router.kind %q", cfg.Router.Kind)
	}
}
