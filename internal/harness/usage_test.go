package harness

// W12 usage reporting tests (§7.5/§9.4): the cumulative snapshot folds
// message usage events, degrades provenance to "estimated" when any
// event is estimated, and lands on /internal/vm/metrics as a
// {kind: "usage"} payload on turn boundaries + at run end.

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

func TestUsageReporterProvenanceAndTotals(t *testing.T) {
	cb := NewCallbacks("http://unused", "tok", slog.New(slog.DiscardHandler))
	u := newUsageReporter(cb, slog.New(slog.DiscardHandler))

	// Two measured events, then one estimated → snapshot degrades.
	u.observe([]AgentEvent{
		{Kind: "message_end", Usage: &Usage{Input: 100, Output: 50, TotalTokens: 150, Provenance: ProvenanceMeasured}},
	})
	snap := u.snapshot()
	if snap.Provenance != ProvenanceMeasured || snap.TotalTokens != 150 || snap.Input != 100 || snap.Output != 50 {
		t.Fatalf("snapshot after measured events = %+v", snap)
	}
	u.observe([]AgentEvent{
		{Kind: "message_end", Usage: &Usage{Input: 10, Output: 0, TotalTokens: 10, Provenance: ProvenanceEstimated}},
	})
	snap = u.snapshot()
	if snap.Provenance != ProvenanceEstimated {
		t.Fatalf("provenance = %q, want estimated (any estimate degrades the snapshot)", snap.Provenance)
	}
	if snap.TotalTokens != 160 {
		t.Fatalf("total tokens = %d, want 160 (cumulative)", snap.TotalTokens)
	}

	// Turn boundary counters.
	u.observe([]AgentEvent{{Kind: "turn_end"}, {Kind: "turn_end"}})
	if snap := u.snapshot(); snap.TurnsCompleted != 2 {
		t.Fatalf("turns_completed = %d, want 2", snap.TurnsCompleted)
	}
	if snap.Kind != "usage" {
		t.Fatalf("payload kind = %q, want usage", snap.Kind)
	}
}

func TestUsageReporterEstimatedFromStart(t *testing.T) {
	cb := NewCallbacks("http://unused", "tok", slog.New(slog.DiscardHandler))
	u := newUsageReporter(cb, slog.New(slog.DiscardHandler))
	u.observe([]AgentEvent{
		{Kind: "message_end", Usage: EstimatedUsage(80, 40)}, // generic stdio
	})
	snap := u.snapshot()
	if snap.Provenance != ProvenanceEstimated || snap.Input != 20 || snap.Output != 10 {
		t.Fatalf("snapshot = %+v", snap)
	}
}

func TestUsageMetricsCallbackPostsToMetrics(t *testing.T) {
	var mu sync.Mutex
	var got map[string]any
	var auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/internal/vm/metrics" {
			t.Errorf("path = %s, want /internal/vm/metrics", r.URL.Path)
		}
		auth = r.Header.Get("Authorization")
		var body struct {
			Payload map[string]any `json:"payload"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		got = body.Payload
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	cb := NewCallbacks(srv.URL, "cb-token", slog.New(slog.DiscardHandler))
	cb.Client = srv.Client()
	if err := cb.Metrics(context.Background(), UsageReport{
		Kind: "usage", Input: 5, Output: 7, TotalTokens: 12,
		Provenance: ProvenanceMeasured, TurnsCompleted: 1,
	}); err != nil {
		t.Fatalf("Metrics: %v", err)
	}
	if auth != "Bearer cb-token" {
		t.Fatalf("auth = %q", auth)
	}
	mu.Lock()
	defer mu.Unlock()
	if got == nil || got["kind"] != "usage" || got["provenance"] != ProvenanceMeasured || got["turns_completed"] != float64(1) {
		t.Fatalf("usage payload = %v", got)
	}
	if got["total_tokens"] != float64(12) {
		t.Fatalf("total_tokens = %v", got["total_tokens"])
	}
}
