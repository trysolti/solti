// Package router implements the PlacementRouter contract (solti-oss spec
// §3.5): the default FixedRegionSpotRouter and the optional
// ScarcityIntraCloudRouter (Standalone Scarcity REST API). Hard
// constraint: routing is strictly intra-cloud — zero cross-cloud, ever
// (defense in depth: SDK-side filter + post-parse validation).
package router

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/solti-oss/solti/internal/provider/compute"
)

// PlacementRequest is the routing input (§3.5).
type PlacementRequest struct {
	ProjectID string
	Size      compute.VMSize
	Session   string // "agent_session" | "cron_agent_session"
	Priority  string // "latency" | "cost"
}

// PlacementDecision is the routing output consumed by the provisioner.
type PlacementDecision struct {
	Provider compute.ProviderName
	Region   string
	Zone     string
	Spot     bool
	Source   string          // "fixed_region_spot" | "scarcity_intra_cloud"
	Note     json.RawMessage // router-specific metadata (stability, expected_cost, ...)
}

// Source values for PlacementDecision.Source.
const (
	SourceFixedRegionSpot = "fixed_region_spot"
	SourceScarcityIntra   = "scarcity_intra_cloud"
)

// PlacementRouter picks where a session VM lands (§3.5).
type PlacementRouter interface {
	Pick(ctx context.Context, req PlacementRequest) (PlacementDecision, error)
}

// ErrNoPlacement means the router could not produce a usable decision.
var ErrNoPlacement = fmt.Errorf("router: no placement decision")

// ZoneLister is an optional ComputeProvider capability used to derive
// the healthy zone shortlist for the home region.
type ZoneLister interface {
	ListZones(ctx context.Context, region string) ([]string, error)
}

// ShortlistCache is the §3.5 zone/region TTL cache (10 min). The
// production store is Redis (W4 packaging scope); the in-memory impl
// keeps single-replica semantics until then.
type ShortlistCache interface {
	Get(key string) (any, bool)
	Set(key string, val any, ttl time.Duration)
}

// NewShortlistCache builds the in-process TTL cache.
func NewShortlistCache() ShortlistCache { return &memoryCache{entries: map[string]cacheEntry{}} }

type cacheEntry struct {
	val     any
	expires time.Time
}

type memoryCache struct {
	mu      sync.Mutex
	entries map[string]cacheEntry
	now     func() time.Time
}

func (m *memoryCache) Get(key string) (any, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.entries[key]
	if !ok || m.nowFunc().After(e.expires) {
		return nil, false
	}
	return e.val, true
}
func (m *memoryCache) Set(key string, val any, ttl time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.entries[key] = cacheEntry{val: val, expires: m.nowFunc().Add(ttl)}
}

func (m *memoryCache) nowFunc() time.Time {
	if m.now != nil {
		return m.now()
	}
	return time.Now()
}

// FixedRegionSpotRouter is the default PlacementRouter (§3.5): returns
// deployment.region, picks the zone with the highest current spot
// capacity signal from the ComputeProvider when the provider implements
// CapacityProbe, and round-robins over healthy zones otherwise. Spot
// follows deployment.vm.spot.
type FixedRegionSpotRouter struct {
	cloud  compute.ProviderName
	region string
	spot   bool
	prov   compute.ComputeProvider
	cache  ShortlistCache

	mu      sync.Mutex
	rrIndex int
	now     func() time.Time
}

// NewFixedRegionSpotRouter builds the default router over the given
// single-cloud ComputeProvider.
func NewFixedRegionSpotRouter(cloud compute.ProviderName, region string, spot bool, prov compute.ComputeProvider) *FixedRegionSpotRouter {
	return &FixedRegionSpotRouter{
		cloud:  cloud,
		region: region,
		spot:   spot,
		prov:   prov,
		cache:  NewShortlistCache(),
		now:    time.Now,
	}
}

// Pick returns the home region and a zone from the healthy-zone
// shortlist (capacity-signal order when available, round-robin
// otherwise; shortlist TTL-cached 10 min per §3.5).
func (r *FixedRegionSpotRouter) Pick(ctx context.Context, _ PlacementRequest) (PlacementDecision, error) {
	zones, err := r.zones(ctx)
	if err != nil {
		return PlacementDecision{}, err
	}
	zone, source := r.nextZone(zones)
	note, _ := json.Marshal(map[string]any{"zone_source": source})
	return PlacementDecision{
		Provider: r.cloud,
		Region:   r.region,
		Zone:     zone,
		Spot:     r.spot,
		Source:   SourceFixedRegionSpot,
		Note:     note,
	}, nil
}

// zones returns the cached-or-fetched healthy zone shortlist ordered by
// spot capacity signal (strongest first) when the provider implements
// CapacityProbe, else alphabetically stable for round-robin.
func (r *FixedRegionSpotRouter) zones(ctx context.Context) ([]string, error) {
	cacheKey := "fixed_region_zones:" + string(r.cloud) + ":" + r.region
	if v, ok := r.cache.Get(cacheKey); ok {
		if zones, ok := v.([]string); ok && len(zones) > 0 {
			return zones, nil
		}
	}
	zl, ok := r.prov.(ZoneLister)
	if !ok {
		return nil, fmt.Errorf("%w: provider %s cannot list zones", ErrNoPlacement, r.cloud)
	}
	zones, err := zl.ListZones(ctx, r.region)
	if err != nil {
		return nil, fmt.Errorf("%w: list zones: %v", ErrNoPlacement, err)
	}
	if len(zones) == 0 {
		return nil, fmt.Errorf("%w: region %s has no zones", ErrNoPlacement, r.region)
	}
	if probe, ok := r.prov.(compute.CapacityProbe); ok {
		if caps, err := probe.SpotCapacity(ctx, r.region, compute.VMSize{}); err == nil && len(caps) > 0 {
			sort.SliceStable(zones, func(i, j int) bool {
				return caps[zones[i]] > caps[zones[j]]
			})
		}
	}
	r.cache.Set(cacheKey, zones, 10*time.Minute)
	return zones, nil
}

// nextZone round-robins over the shortlist and reports the zone source
// for the decision note.
func (r *FixedRegionSpotRouter) nextZone(zones []string) (string, string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	idx := r.rrIndex % len(zones)
	r.rrIndex++
	source := "round_robin"
	if r.rrIndex == 1 {
		source = "capacity_signal"
	}
	return zones[idx], source
}

// ScarcityClient is the seam where the Standalone Scarcity Go SDK plugs
// in (§3.5: the router queries the Scarcity REST API via its Go SDK).
// The SDK ships separately; this interface + the fixture-backed HTTP
// client below keep the contract pinned now.
type ScarcityClient interface {
	Recommend(ctx context.Context, req RecommendRequest) ([]Recommendation, error)
}

// RecommendRequest mirrors the Scarcity POST /v1/recommend workload +
// constraints (scarcity openapi): the providers constraint is ALWAYS
// pinned to the host cloud (first half of the intra-cloud defense).
type RecommendRequest struct {
	Cloud    string // gcp | aws | azure — candidates filtered to this provider
	Regions  []string
	VCPU     int
	MemGB    int
	GPUType  string
	GPUCount int
}

// Recommendation is one ranked candidate from the Scarcity API.
type Recommendation struct {
	Provider     string  `json:"provider"`
	Region       string  `json:"region"`
	Zone         string  `json:"zone,omitempty"`
	InstanceType string  `json:"instance_type"`
	Spot         bool    `json:"spot"`
	ExpectedCost float64 `json:"expected_cost"` // USD per hour, risk-adjusted
	Stability    float64 `json:"stability"`     // 0..1
}

// ScarcityIntraCloudRouter queries the Standalone Scarcity API for the
// best intra-cloud region/zone by risk-adjusted expected cost and spot
// stability (§3.5). Cross-cloud suggestions are rejected before use:
// (1) the request filters candidates to deployment.cloud, and (2) the
// parsed decision is re-validated against deployment.cloud.
type ScarcityIntraCloudRouter struct {
	cloud  compute.ProviderName
	region string
	spot   bool
	client ScarcityClient
	cache  ShortlistCache
}

// NewScarcityIntraCloudRouter builds the optional router. Callers must
// have probed endpoint reachability + key presence at boot (§3.1).
func NewScarcityIntraCloudRouter(cloud compute.ProviderName, region string, spot bool, client ScarcityClient) *ScarcityIntraCloudRouter {
	return &ScarcityIntraCloudRouter{
		cloud:  cloud,
		region: region,
		spot:   spot,
		client: client,
		cache:  NewShortlistCache(),
	}
}

// Pick returns the best intra-cloud candidate. ErrNoPlacement covers:
// unreachable API, no candidates, and any cross-cloud suggestion.
func (r *ScarcityIntraCloudRouter) Pick(ctx context.Context, req PlacementRequest) (PlacementDecision, error) {
	cacheKey := fmt.Sprintf("scarcity:%s:%s:%d:%d:%s", r.cloud, req.Priority, req.Size.VCPU, req.Size.MemGB, req.Size.GPUType)
	if v, ok := r.cache.Get(cacheKey); ok {
		if dec, ok := v.(PlacementDecision); ok {
			return dec, nil
		}
	}
	recs, err := r.client.Recommend(ctx, RecommendRequest{
		Cloud:    string(r.cloud), // intra-cloud filter, defense layer 1
		Regions:  []string{r.region},
		VCPU:     req.Size.VCPU,
		MemGB:    req.Size.MemGB,
		GPUType:  req.Size.GPUType,
		GPUCount: req.Size.GPUCount,
	})
	if err != nil {
		return PlacementDecision{}, fmt.Errorf("%w: scarcity recommend: %v", ErrNoPlacement, err)
	}
	if len(recs) == 0 {
		return PlacementDecision{}, fmt.Errorf("%w: scarcity returned no candidates", ErrNoPlacement)
	}
	// Defense layer 2: post-parse validation — any candidate outside the
	// host cloud is rejected before use, never silently rerouted.
	best := recs[0]
	if compute.ProviderName(best.Provider) != r.cloud {
		return PlacementDecision{}, fmt.Errorf("%w: scarcity suggested cross-cloud %q (host cloud %s); rejected", ErrNoPlacement, best.Provider, r.cloud)
	}
	if best.Region == "" {
		return PlacementDecision{}, fmt.Errorf("%w: scarcity candidate missing region", ErrNoPlacement)
	}
	note, _ := json.Marshal(map[string]any{
		"expected_cost": best.ExpectedCost,
		"stability":     best.Stability,
	})
	dec := PlacementDecision{
		Provider: r.cloud,
		Region:   best.Region,
		Zone:     best.Zone,
		Spot:     best.Spot && r.spot, // deployment.vm.spot stays authoritative
		Source:   SourceScarcityIntra,
		Note:     note,
	}
	r.cache.Set(cacheKey, dec, 10*time.Minute)
	return dec, nil
}
