package cost

// Shared §9.4 spend aggregation (solti-oss spec): the month-to-date
// spend math used BOTH by the scheduler's monthly-cap check and by the
// API's GET .../cron-agent-sessions/{id}/spend endpoint (§9.3). One
// implementation, two consumers — the endpoint aggregates exactly what
// the cap check aggregates.

import (
	"context"
	"encoding/json"
	"time"
)

// RunCost is the §9.4 estimated cost breakdown for one run (or an
// aggregate window): VM elapsed × hourly estimate + token cost over the
// reported §7.5 usage.
type RunCost struct {
	VMUSD     float64 `json:"vm_usd"`
	TokensUSD float64 `json:"tokens_usd"`
	TotalUSD  float64 `json:"total_usd"`
}

// TokenPricer is the §11 token-pricing seam shared by the scheduler and
// the API spend endpoint (*Estimator and test fakes satisfy it).
type TokenPricer interface {
	CostForTokens(ctx context.Context, provider, model string, usage TokenUsage) (TokenCost, error)
}

// SpendRow is one run's cost inputs (an agent_sessions projection): the
// stored §11 VM hourly estimate, the §7.5 usage snapshot, and the
// template (for model pricing). StartedAt/FinishedAt bound the billed
// VM time; unfinished runs bill up to the aggregation's `now`.
type SpendRow struct {
	StartedAt    *time.Time
	FinishedAt   *time.Time
	Template     json.RawMessage
	CostEstimate json.RawMessage
	Usage        json.RawMessage
}

// SpendResult is RunSpend's outcome: the §9.4 breakdown plus the §7.5
// estimation-honesty fields (provenance travels with the number).
type SpendResult struct {
	Cost RunCost
	// TokensProvenance is the usage snapshot's provenance ("measured"/
	// "estimated", §7.5) or "none" when no usable usage was reported.
	TokensProvenance string
	// TokensMatched is true when the model matched a price-table entry
	// (false = conservative fallback price).
	TokensMatched bool
}

// MonthStartUTC returns the start of the UTC calendar month containing
// now — the §9.4 monthly-cap window ("calendar month").
func MonthStartUTC(now time.Time) time.Time {
	return time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
}

// SpendElapsed is the billed VM time for one spend row relative to now:
// StartedAt → FinishedAt (unfinished rows bill to now; never negative;
// no started_at = zero billed time).
func SpendElapsed(row SpendRow, now time.Time) time.Duration {
	elapsed := time.Duration(0)
	if row.StartedAt == nil {
		return elapsed
	}
	end := now
	if row.FinishedAt != nil {
		end = *row.FinishedAt
	}
	if end.After(*row.StartedAt) {
		elapsed = end.Sub(*row.StartedAt)
	}
	return elapsed
}

// RunSpend computes the §9.4 breakdown for one run's inputs over an
// explicit elapsed VM time: VM elapsed × cost_estimate.usd_per_hour +
// CostForTokens over the reported §7.5 usage. An absent/unparseable
// usage snapshot (or no pricer) contributes zero tokens and provenance
// "none"; a snapshot without a provenance key keeps it empty, matching
// what the row stored.
func RunSpend(ctx context.Context, pricer TokenPricer, row SpendRow, elapsed time.Duration) SpendResult {
	var est struct {
		USDPerHour float64 `json:"usd_per_hour"`
	}
	_ = json.Unmarshal(row.CostEstimate, &est)
	res := SpendResult{Cost: RunCost{VMUSD: est.USDPerHour * elapsed.Hours()}, TokensProvenance: "none"}
	var usage struct {
		Input       int64  `json:"input"`
		Output      int64  `json:"output"`
		CacheRead   int64  `json:"cache_read"`
		CacheWrite  int64  `json:"cache_write"`
		TotalTokens int64  `json:"total_tokens"`
		Provenance  string `json:"provenance"` // measured | estimated (§7.5)
	}
	if pricer != nil && len(row.Usage) > 0 && json.Unmarshal(row.Usage, &usage) == nil && usage.TotalTokens > 0 {
		provider, model := templateModel(row.Template)
		if tc, err := pricer.CostForTokens(ctx, provider, model, TokenUsage{
			Input:      usage.Input,
			Output:     usage.Output,
			CacheRead:  usage.CacheRead,
			CacheWrite: usage.CacheWrite,
		}); err == nil {
			res.Cost.TokensUSD = tc.Total
			res.TokensMatched = tc.Matched
		}
		res.TokensProvenance = usage.Provenance
	}
	res.Cost.TotalUSD = res.Cost.VMUSD + res.Cost.TokensUSD
	return res
}

// MonthSpend aggregates the §9.4 month-to-date spend over rows created
// in the window: per row, VM time is StartedAt → FinishedAt (or now),
// summed into one breakdown.
func MonthSpend(ctx context.Context, pricer TokenPricer, rows []SpendRow, now time.Time) RunCost {
	var out RunCost
	for _, row := range rows {
		res := RunSpend(ctx, pricer, row, SpendElapsed(row, now))
		out.VMUSD += res.Cost.VMUSD
		out.TokensUSD += res.Cost.TokensUSD
		out.TotalUSD += res.Cost.TotalUSD
	}
	return out
}

// templateModel reads the §6.3 model_provider/model pair used for token
// pricing.
func templateModel(template json.RawMessage) (string, string) {
	var tpl struct {
		Provider string `json:"model_provider"`
		Model    string `json:"model"`
	}
	_ = json.Unmarshal(template, &tpl)
	return tpl.Provider, tpl.Model
}
