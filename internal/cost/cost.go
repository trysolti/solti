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
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/solti-oss/solti/internal/provider/compute"
)

//go:embed price_table.json
var bundledTableJSON []byte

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

// Estimator resolves estimates from the bundled table or a url: override.
type Estimator struct {
	// Source is "bundled" or the raw "url:<json-url>" config value.
	Source string
	HTTP   *http.Client

	mu         sync.Mutex
	overridden *Table
	fetchedAt  time.Time
	now        func() time.Time
}

// NewEstimator builds the estimator from the §3.1 cost.price_table value
// ("bundled" | "url:<json-url>").
func NewEstimator(source string) *Estimator {
	if source == "" {
		source = "bundled"
	}
	return &Estimator{Source: source, HTTP: &http.Client{Timeout: 10 * time.Second}, now: time.Now}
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
