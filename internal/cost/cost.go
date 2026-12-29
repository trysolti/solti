// Package cost provides the ESTIMATED cloud-cost visibility kept per
// decision B-1 (§11): a bundled static price table per
// provider/region/size with a typical spot multiplier, overridable by a
// JSON URL refreshed daily. Estimation only — no invoicing, no charging,
// no payment integration anywhere (§1.1).
package cost

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/solti-oss/solti/internal/provider/compute"
)

//go:embed price_table.json
var bundledTableJSON []byte

//go:embed data/model_price_table.json
var bundledModelTableJSON []byte

// dailyRefresh bounds the url: override refresh (§11: refreshed daily).
const dailyRefresh = 24 * time.Hour

// Estimate is the estimated cost for one VM-hour (§11).
type Estimate struct {
	USDPerHour float64 `json:"usd_per_hour"`
	USDTotal   float64 `json:"usd_total,omitempty"` // filled by callers over a session duration
	Source     string  `json:"source"`              // e.g. "bundled" | "url:<json-url>"
}

// Table is one price table snapshot.
type Table struct {
	// Rates maps provider → machine family → USD per hour (on-demand,
	// typical US/multi-region rate).
	Rates map[string]map[string]float64 `json:"rates"`
	// SpotMultiplier scales on-demand rates for spot VMs (§11: typical
	// spot multiplier).
	SpotMultiplier float64 `json:"spot_multiplier"`
}

// Estimator resolves estimates from the bundled table or a url: override
// (both the VM price table and the §11 model price table; independent
// sources, same daily-refresh semantics).
type Estimator struct {
	// Source is "bundled" or the raw "url:<json-url>" config value for
	// the VM price table. ModelSource is the same for the model table
	// (NewEstimator defaults it to Source).
	Source      string
	ModelSource string
	HTTP        *http.Client

	mu         sync.Mutex
	overridden *Table
	fetchedAt  time.Time
	// Model price table state (§11, W12): same daily-refresh pattern,
	// guarded by the same mutex.
	modelOverridden *ModelTable
	modelFetchedAt  time.Time
	now             func() time.Time
}

// NewEstimator builds the estimator from the §3.1 cost.price_table value
// ("bundled" | "url:<json-url>"); the model price table defaults to the
// same source.
func NewEstimator(source string) *Estimator {
	if source == "" {
		source = "bundled"
	}
	return &Estimator{Source: source, ModelSource: source, HTTP: &http.Client{Timeout: 10 * time.Second}, now: time.Now}
}

// NewEstimatorFor builds the estimator with independent VM and model
// price table sources (§11: cost.price_table + cost.model_price_table;
// empty strings fall back to "bundled").
func NewEstimatorFor(price, model string) *Estimator {
	e := NewEstimator(price)
	if model != "" {
		e.ModelSource = model
	}
	return e
}

// BundledTable parses the embedded table (compile-time checked in tests).
func BundledTable() (*Table, error) {
	return parseTable(bundledTableJSON)
}

func parseTable(body []byte) (*Table, error) {
	var t Table
	if err := json.Unmarshal(body, &t); err != nil {
		return nil, fmt.Errorf("cost: parse table: %w", err)
	}
	if t.SpotMultiplier <= 0 {
		t.SpotMultiplier = 0.7
	}
	return &t, nil
}

// EstimateFor returns the estimated USD-per-hour for the shape; unknown
// families yield 0 with a zero-source Estimate (callers must treat 0 as
// "no data", never as free).
func (e *Estimator) EstimateFor(ctx context.Context, provider compute.ProviderName, family string, spot bool) (Estimate, error) {
	table, source, err := e.current(ctx)
	if err != nil {
		return Estimate{}, err
	}
	rate := table.Rates[string(provider)][family]
	if rate == 0 {
		return Estimate{Source: source}, nil
	}
	if spot {
		rate *= table.SpotMultiplier
	}
	return Estimate{USDPerHour: rate, Source: source}, nil
}

// current resolves the effective table, refreshing url overrides daily.
func (e *Estimator) current(ctx context.Context) (*Table, string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.Source == "" || e.Source == "bundled" {
		t, err := BundledTable()
		return t, "bundled", err
	}
	urlTable := strings.TrimPrefix(e.Source, "url:")
	if e.overridden != nil && e.now().Sub(e.fetchedAt) < dailyRefresh {
		return e.overridden, e.Source, nil
	}
	body, err := e.fetch(ctx, urlTable)
	if err != nil {
		// Serve the last good override through a transient fetch error.
		if e.overridden != nil {
			return e.overridden, e.Source, nil
		}
		return nil, "", err
	}
	t, err := parseTable(body)
	if err != nil {
		return nil, "", err
	}
	e.overridden = t
	e.fetchedAt = e.now()
	return t, e.Source, nil
}

// ModelPrice is one model's estimated token price: USD per 1M tokens
// (§11). Missing cache entries mean "no data", not free.
type ModelPrice struct {
	Input      float64 `json:"input"`
	Output     float64 `json:"output"`
	CacheRead  float64 `json:"cache_read,omitempty"`
	CacheWrite float64 `json:"cache_write,omitempty"`
}

// ModelTable is the LLM token-price snapshot (§11): keyed by
// "provider/model" (bare model ids also match). Default is the
// conservative fallback applied to unknown models so budget
// enforcement never silently no-ops on tokens.
type ModelTable struct {
	Source  string                `json:"source"`
	Models  map[string]ModelPrice `json:"models"`
	Default ModelPrice            `json:"default"`
}

// TokenUsage is the token-count shape CostForTokens prices (the §7.5
// Usage shape minus provenance/provider cost).
type TokenUsage struct {
	Input      int64
	Output     int64
	CacheRead  int64
	CacheWrite int64
}

// TokenCost is the estimated per-category token cost (§9.4:
// the {tokens_usd} leg of the {vm_usd, tokens_usd, total_usd}
// breakdown). Matched=false means the conservative Default price was
// applied (unknown model) — callers must surface that in reporting.
type TokenCost struct {
	Input      float64 `json:"input"`
	Output     float64 `json:"output"`
	CacheRead  float64 `json:"cache_read"`
	CacheWrite float64 `json:"cache_write"`
	Total      float64 `json:"total"`
	Source     string  `json:"source"`
	Matched    bool    `json:"matched"`
}

// BundledModelTable parses the embedded model price snapshot
// (compile-time checked in tests).
func BundledModelTable() (*ModelTable, error) {
	return parseModelTable(bundledModelTableJSON)
}

func parseModelTable(body []byte) (*ModelTable, error) {
	var t ModelTable
	if err := json.Unmarshal(body, &t); err != nil {
		return nil, fmt.Errorf("cost: parse model table: %w", err)
	}
	if t.Models == nil {
		return nil, fmt.Errorf("cost: parse model table: missing models")
	}
	return &t, nil
}

// CostForTokens prices a usage event against the model price table
// (§11, §9.4): lookup order "provider/model" → "model" → the table's
// conservative Default. USD per 1M token rates; unknown models yield
// Matched=false, never a silently free run.
func (e *Estimator) CostForTokens(ctx context.Context, provider, model string, usage TokenUsage) (TokenCost, error) {
	table, source, err := e.modelTable(ctx)
	if err != nil {
		return TokenCost{}, err
	}
	price, matched := table.Models[provider+"/"+model]
	if !matched && model != "" {
		price, matched = table.Models[model]
	}
	if !matched && model != "" {
		// Presets report bare model ids; match them against the
		// "provider/model" snapshot keys deterministically.
		for _, key := range slices.Sorted(maps.Keys(table.Models)) {
			if _, id, ok := strings.Cut(key, "/"); ok && id == model {
				price, matched = table.Models[key], true
				break
			}
		}
	}
	if !matched {
		price = table.Default
	}
	const perMillion = 1e6
	c := TokenCost{
		Input:      float64(usage.Input) / perMillion * price.Input,
		Output:     float64(usage.Output) / perMillion * price.Output,
		CacheRead:  float64(usage.CacheRead) / perMillion * price.CacheRead,
		CacheWrite: float64(usage.CacheWrite) / perMillion * price.CacheWrite,
		Source:     source,
		Matched:    matched,
	}
	c.Total = c.Input + c.Output + c.CacheRead + c.CacheWrite
	return c, nil
}

// modelTable resolves the effective model price table (§11), refreshing
// url overrides daily — mirrors current(), driven by ModelSource.
func (e *Estimator) modelTable(ctx context.Context) (*ModelTable, string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.ModelSource == "" || e.ModelSource == "bundled" {
		t, err := BundledModelTable()
		return t, "bundled", err
	}
	urlTable := strings.TrimPrefix(e.ModelSource, "url:")
	if e.modelOverridden != nil && e.now().Sub(e.modelFetchedAt) < dailyRefresh {
		return e.modelOverridden, e.ModelSource, nil
	}
	body, err := e.fetch(ctx, urlTable)
	if err != nil {
		// Serve the last good override through a transient fetch error.
		if e.modelOverridden != nil {
			return e.modelOverridden, e.ModelSource, nil
		}
		return nil, "", err
	}
	t, err := parseModelTable(body)
	if err != nil {
		return nil, "", err
	}
	e.modelOverridden = t
	e.modelFetchedAt = e.now()
	return t, e.ModelSource, nil
}

func (e *Estimator) fetch(ctx context.Context, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("cost: fetch table: %w", err)
	}
	resp, err := e.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("cost: fetch table: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("cost: fetch table: HTTP %d", resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 4<<20))
}
