package router

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// HTTPScarcityClient talks to the Standalone Scarcity REST API (scarcity
// openapi: POST /v1/recommend, GET /v1/meta). It is the fixture-tested
// stand-in until the dedicated Scarcity Go SDK ships; the SDK will
// implement ScarcityClient and slot in behind NewScarcityClient without
// touching the router.
type HTTPScarcityClient struct {
	BaseURL string // e.g. https://api.scarcity.solti.run (no trailing slash)
	APIKey  string // sk_ key VALUE resolved from the configured env var name
	HTTP    *http.Client
}

// NewScarcityClient builds the REST client with a bounded timeout.
func NewScarcityClient(baseURL, apiKey string) *HTTPScarcityClient {
	return &HTTPScarcityClient{
		BaseURL: strings.TrimRight(baseURL, "/"),
		APIKey:  apiKey,
		HTTP:    &http.Client{Timeout: 10 * time.Second},
	}
}

// Ping probes reachability for the §3.1 boot fail-fast rule ("boot fails
// fast on ... scarcity_intra_cloud without a reachable Scarcity endpoint
// + key").
func (c *HTTPScarcityClient) Ping(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+"/v1/meta", nil)
	if err != nil {
		return fmt.Errorf("scarcity ping: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.APIKey)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("scarcity ping: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode >= 500 {
		return fmt.Errorf("scarcity ping: endpoint unhealthy (HTTP %d)", resp.StatusCode)
	}
	return nil
}

// Recommend posts the workload + constraints and parses ranked
// candidates. The providers constraint is always pinned to req.Cloud —
// the router re-validates afterwards (defense in depth, §3.5).
func (c *HTTPScarcityClient) Recommend(ctx context.Context, req RecommendRequest) ([]Recommendation, error) {
	body := map[string]any{
		"workload": map[string]any{
			"vcpu_min":   req.VCPU,
			"mem_gb_min": req.MemGB,
			"gpu":        req.GPUType != "" || req.GPUCount > 0,
		},
		"constraints": map[string]any{
			"providers": []string{req.Cloud},
			"regions":   req.Regions,
		},
	}
	buf, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("scarcity recommend: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/v1/recommend", bytes.NewReader(buf))
	if err != nil {
		return nil, fmt.Errorf("scarcity recommend: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+c.APIKey)
	resp, err := c.HTTP.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("scarcity recommend: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		probe, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("scarcity recommend: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(probe)))
	}
	var parsed struct {
		Recommendations []Recommendation `json:"recommendations"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&parsed); err != nil {
		return nil, fmt.Errorf("scarcity recommend: decode: %w", err)
	}
	return parsed.Recommendations, nil
}
