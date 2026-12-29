package server

// §9.3 PATCH null-clearing decode tests (pure JSON semantics, no DB):
// absent = unchanged, explicit JSON null = clear, value = set — for the
// W12 guardrail fields monthly_budget_usd / disable_after_failures /
// precheck_url.

import (
	"encoding/json"
	"testing"
)

func decodeCronUpdate(t *testing.T, body string) cronUpdateRequest {
	t.Helper()
	var req cronUpdateRequest
	if err := json.Unmarshal([]byte(body), &req); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
	return req
}

func TestCronUpdateNullClearDecoding(t *testing.T) {
	t.Run("absent fields are unchanged", func(t *testing.T) {
		req := decodeCronUpdate(t, `{"enabled":false}`)
		if req.MonthlyBudgetUSD.Present || req.DisableAfterFailures.Present || req.PrecheckURL.Present {
			t.Fatalf("absent guardrails must not be Present: %+v", req)
		}
	})

	t.Run("values set", func(t *testing.T) {
		req := decodeCronUpdate(t, `{"monthly_budget_usd":25.5,"disable_after_failures":3,"precheck_url":"https://ops.example/ready"}`)
		if !req.MonthlyBudgetUSD.Present || req.MonthlyBudgetUSD.Null || req.MonthlyBudgetUSD.Value != 25.5 {
			t.Fatalf("monthly_budget_usd = %+v", req.MonthlyBudgetUSD)
		}
		if !req.DisableAfterFailures.Present || req.DisableAfterFailures.Null || req.DisableAfterFailures.Value != 3 {
			t.Fatalf("disable_after_failures = %+v", req.DisableAfterFailures)
		}
		if !req.PrecheckURL.Present || req.PrecheckURL.Null || req.PrecheckURL.Value != "https://ops.example/ready" {
			t.Fatalf("precheck_url = %+v", req.PrecheckURL)
		}
	})

	t.Run("explicit nulls clear", func(t *testing.T) {
		req := decodeCronUpdate(t, `{"monthly_budget_usd":null,"disable_after_failures":null,"precheck_url":null}`)
		if !req.MonthlyBudgetUSD.Present || !req.MonthlyBudgetUSD.Null {
			t.Fatalf("monthly_budget_usd = %+v, want Present+Null", req.MonthlyBudgetUSD)
		}
		if !req.DisableAfterFailures.Present || !req.DisableAfterFailures.Null {
			t.Fatalf("disable_after_failures = %+v, want Present+Null", req.DisableAfterFailures)
		}
		if !req.PrecheckURL.Present || !req.PrecheckURL.Null {
			t.Fatalf("precheck_url = %+v, want Present+Null", req.PrecheckURL)
		}
		// The three-state projection: nulls map to (true, nil) → SQL NULL.
		if p, v := clearableValue(req.MonthlyBudgetUSD); !p || v != nil {
			t.Fatalf("clearableValue(null budget) = (%v, %v), want (true, nil)", p, v)
		}
		if p, v := clearableValue(req.PrecheckURL); !p || v != nil {
			t.Fatalf("clearableValue(null precheck) = (%v, %v), want (true, nil)", p, v)
		}
	})

	t.Run("clearableValue three states", func(t *testing.T) {
		if p, v := clearableValue(decodeCronUpdate(t, `{}`).MonthlyBudgetUSD); p || v != nil {
			t.Fatalf("absent = (%v, %v), want (false, nil)", p, v)
		}
		if p, v := clearableValue(decodeCronUpdate(t, `{"monthly_budget_usd":7}`).MonthlyBudgetUSD); !p || v != float64(7) {
			t.Fatalf("value = (%v, %v), want (true, 7)", p, v)
		}
	})
}
