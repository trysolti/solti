package cost

// W12 model price table tests (§11, §9.4): the bundled snapshot parses,
// CostForTokens prices input/output/cache tiers per 1M tokens, bare
// model ids match, unknown models fall back to the conservative
// Default (Matched=false, never free), and url: overrides refresh with
// last-good caching.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/solti-oss/solti/internal/provider/compute"
)

func TestBundledModelTableParses(t *testing.T) {
	tbl, err := BundledModelTable()
	if err != nil {
		t.Fatalf("BundledModelTable error = %v", err)
	}
	if len(tbl.Models) < 20 {
		t.Fatalf("bundled model snapshot too small: %d entries", len(tbl.Models))
	}
	if tbl.Source == "" {
		t.Fatal("bundled model snapshot must note its source")
	}
	var zero ModelPrice
	if tbl.Default == zero {
		t.Fatal("bundled model snapshot missing the conservative Default price")
	}
	if p := tbl.Models["anthropic/claude-sonnet-4-5"]; p.Input != 3.0 || p.Output != 15.0 || p.CacheRead != 0.3 || p.CacheWrite != 3.75 {
		t.Fatalf("claude-sonnet-4-5 price = %+v", p)
	}
}

func TestCostForTokensKnownModelMath(t *testing.T) {
	e := NewEstimator("bundled")
	tc, err := e.CostForTokens(context.Background(), "anthropic", "claude-sonnet-4-5", TokenUsage{
		Input: 1_000_000, Output: 500_000, CacheRead: 250_000, CacheWrite: 100_000,
	})
	if err != nil {
		t.Fatalf("CostForTokens error = %v", err)
	}
	if !tc.Matched {
		t.Fatal("known model must be Matched")
	}
	if tc.Source != "bundled" {
		t.Fatalf("source = %q, want bundled", tc.Source)
	}
	want := 1*3.0 + 0.5*15.0 + 0.25*0.3 + 0.1*3.75
	if diff := tc.Total - want; diff < -1e-9 || diff > 1e-9 {
		t.Fatalf("total = %v, want %v", tc.Total, want)
	}
	if tc.Input != 3.0 || tc.Output != 7.5 {
		t.Fatalf("breakdown = %+v", tc)
	}
}

func TestCostForTokensBareModelAndProviderPrefix(t *testing.T) {
	e := NewEstimator("bundled")
	full, err := e.CostForTokens(context.Background(), "openai", "gpt-4o", TokenUsage{Input: 1_000_000})
	if err != nil || !full.Matched {
		t.Fatalf("provider/model lookup: cost=%+v err=%v", full, err)
	}
	bare, err := e.CostForTokens(context.Background(), "", "gpt-4o", TokenUsage{Input: 1_000_000})
	if err != nil || !bare.Matched || bare.Input != full.Input {
		t.Fatalf("bare model lookup: cost=%+v err=%v (full=%+v)", bare, err, full)
	}
}

func TestCostForTokensUnknownModelUsesConservativeDefault(t *testing.T) {
	e := NewEstimator("bundled")
	tc, err := e.CostForTokens(context.Background(), "acme", "model-z", TokenUsage{Input: 1_000_000, Output: 1_000_000})
	if err != nil {
		t.Fatalf("CostForTokens error = %v", err)
	}
	if tc.Matched {
		t.Fatal("unknown model must not claim Matched")
	}
	tbl, _ := BundledModelTable()
	want := tbl.Default.Input + tbl.Default.Output
	if tc.Total < want {
		t.Fatalf("fallback total = %v, want >= default %v", tc.Total, want)
	}
	if tc.Total == 0 {
		t.Fatal("unknown model priced free — budget enforcement would silently no-op")
	}
}

func TestModelTableURLOverrideAndLastGood(t *testing.T) {
	seen := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen++
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"models":{"acme/cheap":{"input":0.01,"output":0.02}},"default":{"input":1,"output":2}}`))
	}))
	defer srv.Close()

	e := NewEstimator("url:" + srv.URL)
	tc, err := e.CostForTokens(context.Background(), "acme", "cheap", TokenUsage{Input: 1_000_000})
	if err != nil || !tc.Matched || tc.Input != 0.01 {
		t.Fatalf("url override cost = %+v err = %v", tc, err)
	}
	if tc.Source != "url:"+srv.URL {
		t.Fatalf("source = %q", tc.Source)
	}
	// Refresh window: the cached override is served without refetch.
	if _, err := e.CostForTokens(context.Background(), "acme", "cheap", TokenUsage{Input: 1_000_000}); err != nil {
		t.Fatalf("cached lookup error = %v", err)
	}
	if seen != 1 {
		t.Fatalf("fetches = %d, want 1 (daily refresh window)", seen)
	}
	// Transient failure keeps the last good override (never spins).
	e.mu.Lock()
	e.fetchedAt = e.now().Add(-2 * dailyRefresh)
	e.mu.Unlock()
	srv.Close()
	tc, err = e.CostForTokens(context.Background(), "acme", "cheap", TokenUsage{Input: 1_000_000})
	if err != nil || !tc.Matched {
		t.Fatalf("last-good override cost = %+v err = %v", tc, err)
	}
}

func TestModelTableURLErrorsWithoutCache(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	e := NewEstimator("url:" + srv.URL)
	if _, err := e.CostForTokens(context.Background(), "x", "y", TokenUsage{}); err == nil {
		t.Fatal("expected fetch error with no cached override")
	}
}

func TestIndependentVMAndModelSources(t *testing.T) {
	// VM table: bundled; model table: url override — the two §11 keys
	// resolve independently.
	mdl := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"models":{"acme/cheap":{"input":0.01,"output":0.02}},"default":{"input":1,"output":2}}`))
	}))
	defer mdl.Close()
	e := NewEstimatorFor("bundled", "url:"+mdl.URL)
	vm, err := e.EstimateFor(context.Background(), compute.GCP, "e2-small", false)
	if err != nil || vm.USDPerHour != 0.0167 || vm.Source != "bundled" {
		t.Fatalf("VM estimate = %+v err = %v (want bundled table)", vm, err)
	}
	tc, err := e.CostForTokens(context.Background(), "acme", "cheap", TokenUsage{Input: 1_000_000})
	if err != nil || !tc.Matched || tc.Input != 0.01 || tc.Source != "url:"+mdl.URL {
		t.Fatalf("model cost = %+v err = %v (want url override)", tc, err)
	}
}
