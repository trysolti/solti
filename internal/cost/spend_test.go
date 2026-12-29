package cost

// §9.4 shared spend-math tests: the month window, per-run breakdown,
// and the month-to-date aggregation used by both the scheduler's
// monthly-cap check and the API's §9.3 spend endpoint.

import (
	"context"
	"testing"
	"time"
)

type fakePricer struct {
	total   float64
	matched bool
	err     error
}

func (f fakePricer) CostForTokens(_ context.Context, _, _ string, _ TokenUsage) (TokenCost, error) {
	if f.err != nil {
		return TokenCost{}, f.err
	}
	return TokenCost{Total: f.total, Matched: f.matched, Source: "fake"}, nil
}

func TestMonthStartUTC(t *testing.T) {
	got := MonthStartUTC(time.Date(2026, 12, 15, 9, 30, 0, 0, time.UTC))
	if got != (time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("MonthStartUTC = %v", got)
	}
}

func TestSpendElapsed(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	start := now.Add(-2 * time.Hour)
	finished := now.Add(-time.Hour)
	cases := []struct {
		name string
		row  SpendRow
		want time.Duration
	}{
		{"no start", SpendRow{}, 0},
		{"finished run", SpendRow{StartedAt: &start, FinishedAt: &finished}, time.Hour},
		{"running bills to now", SpendRow{StartedAt: &start}, 2 * time.Hour},
		{"finished before start clamps to 0", SpendRow{StartedAt: &now, FinishedAt: &start}, 0},
	}
	for _, tc := range cases {
		if got := SpendElapsed(tc.row, now); got != tc.want {
			t.Fatalf("%s: SpendElapsed = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestRunSpendBreakdown(t *testing.T) {
	row := SpendRow{
		Template:     []byte(`{"model_provider":"anthropic","model":"claude-sonnet-4-5"}`),
		CostEstimate: []byte(`{"usd_per_hour":0.02}`),
		Usage:        []byte(`{"input":1000000,"output":0,"total_tokens":1000000,"provenance":"measured"}`),
	}
	res := RunSpend(context.Background(), fakePricer{total: 3, matched: true}, row, 2*time.Hour)
	if res.Cost.VMUSD < 0.0399 || res.Cost.VMUSD > 0.0401 {
		t.Fatalf("vm_usd = %v, want 0.04", res.Cost.VMUSD)
	}
	if res.Cost.TokensUSD != 3 {
		t.Fatalf("tokens_usd = %v, want 3", res.Cost.TokensUSD)
	}
	if res.Cost.TotalUSD < 3.0399 || res.Cost.TotalUSD > 3.0401 {
		t.Fatalf("total_usd = %v, want vm+tokens", res.Cost.TotalUSD)
	}
	if res.TokensProvenance != "measured" || !res.TokensMatched {
		t.Fatalf("honesty fields = %q %v", res.TokensProvenance, res.TokensMatched)
	}

	// No usage → zero tokens, provenance "none", pricer untouched.
	none := RunSpend(context.Background(), fakePricer{total: 99}, SpendRow{CostEstimate: []byte(`{"usd_per_hour":0.02}`)}, time.Hour)
	if none.Cost.TokensUSD != 0 || none.Cost.TotalUSD != 0.02 || none.TokensProvenance != "none" || none.TokensMatched {
		t.Fatalf("no-usage result = %+v", none)
	}

	// Pricer error → VM-only, not a free run.
	errRes := RunSpend(context.Background(), fakePricer{err: context.DeadlineExceeded}, row, time.Hour)
	if errRes.Cost.TokensUSD != 0 || errRes.Cost.TotalUSD != 0.02 {
		t.Fatalf("pricer-error result = %+v", errRes)
	}
}

func TestMonthSpendAggregates(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	s1 := now.Add(-time.Hour)
	f1 := now.Add(-30 * time.Minute)
	rows := []SpendRow{
		{StartedAt: &s1, FinishedAt: &f1, CostEstimate: []byte(`{"usd_per_hour":0.02}`), Usage: []byte(`{"total_tokens":1,"provenance":"measured"}`)},
		{StartedAt: &now, CostEstimate: []byte(`{"usd_per_hour":0.04}`)}, // still running, zero billed so far
	}
	got := MonthSpend(context.Background(), fakePricer{total: 1}, rows, now)
	if got.VMUSD < 0.0099 || got.VMUSD > 0.0101 { // 0.5h × 0.02 + 0
		t.Fatalf("vm_usd = %v, want 0.01", got.VMUSD)
	}
	if got.TokensUSD != 1 {
		t.Fatalf("tokens_usd = %v, want 1", got.TokensUSD)
	}
	if got.TotalUSD < 1.0099 || got.TotalUSD > 1.0101 {
		t.Fatalf("total_usd = %v, want vm+tokens", got.TotalUSD)
	}
}
