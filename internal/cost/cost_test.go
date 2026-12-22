package cost

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/solti-oss/solti/internal/provider/compute"
)

func TestBundledTableParses(t *testing.T) {
	tbl, err := BundledTable()
	if err != nil {
		t.Fatalf("BundledTable error = %v", err)
	}
	if tbl.SpotMultiplier <= 0 || tbl.SpotMultiplier >= 1 {
		t.Fatalf("spot multiplier = %v, want (0,1)", tbl.SpotMultiplier)
	}
	if _, ok := tbl.Rates["gcp"]["e2-small"]; !ok {
		t.Fatal("bundled table missing gcp/e2-small")
	}
}

func TestEstimateForOnDemandAndSpot(t *testing.T) {
	e := NewEstimator("bundled")
	ondemand, err := e.EstimateFor(context.Background(), compute.GCP, "e2-small", false)
	if err != nil {
		t.Fatalf("EstimateFor error = %v", err)
	}
	if ondemand.USDPerHour != 0.0167 || ondemand.Source != "bundled" {
		t.Fatalf("estimate = %+v", ondemand)
	}
	spot, err := e.EstimateFor(context.Background(), compute.GCP, "e2-small", true)
	if err != nil {
		t.Fatalf("EstimateFor error = %v", err)
	}
	if want := 0.0167 * 0.7; spot.USDPerHour < want*0.999 || spot.USDPerHour > want*1.001 {
		t.Fatalf("spot estimate = %v, want on-demand × spot multiplier (%v)", spot.USDPerHour, want)
	}
}

func TestEstimateUnknownFamilyIsZeroNotFree(t *testing.T) {
	e := NewEstimator("bundled")
	est, err := e.EstimateFor(context.Background(), compute.GCP, "x2-mega", false)
	if err != nil {
		t.Fatalf("EstimateFor error = %v", err)
	}
	if est.USDPerHour != 0 {
		t.Fatalf("unknown family estimate = %v, want 0 (no data)", est.USDPerHour)
	}
}

func TestURLOverride(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"rates":{"gcp":{"e2-small":9.99}},"spot_multiplier":0.5}`))
	}))
	defer srv.Close()

	e := NewEstimator("url:" + srv.URL)
	est, err := e.EstimateFor(context.Background(), compute.GCP, "e2-small", false)
	if err != nil {
		t.Fatalf("EstimateFor error = %v", err)
	}
	if est.USDPerHour != 9.99 || est.Source != "url:"+srv.URL {
		t.Fatalf("estimate = %+v", est)
	}
	// Second call is served from the daily cache (no second HTTP hit).
	srv.Close()
	est2, err := e.EstimateFor(context.Background(), compute.GCP, "e2-small", true)
	if err != nil {
		t.Fatalf("cached EstimateFor error = %v", err)
	}
	if est2.USDPerHour != 9.99*0.5 {
		t.Fatalf("cached spot estimate = %v", est2.USDPerHour)
	}
}
