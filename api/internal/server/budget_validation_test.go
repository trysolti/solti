package server

// W12 guardrail validation unit tests (§9.3/§9.4): template budget_usd,
// cron monthly_budget_usd / disable_after_failures bounds, and the
// precheck/webhook http(s) URL rules — pure validators, no DB.

import "testing"

func TestValidateTemplateBudget(t *testing.T) {
	cases := []struct {
		name    string
		budget  float64
		wantErr bool
	}{
		{"unset (0) is valid", 0, false},
		{"positive is valid", 0.5, false},
		{"large is valid", 100, false},
		{"negative is invalid", -0.01, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := validateTemplateBudget(agentSessionTemplate{Prompt: "p", BudgetUSD: tc.budget}); (got != "") != tc.wantErr {
				t.Fatalf("validateTemplateBudget = %q, wantErr = %v", got, tc.wantErr)
			}
		})
	}
}

func TestValidateCronGuardrails(t *testing.T) {
	budget := func(v float64) *float64 { return &v }
	disable := func(v int) *int { return &v }
	cases := []struct {
		name    string
		budget  *float64
		disable *int
		wantErr bool
	}{
		{"both unset", nil, nil, false},
		{"positive budget", budget(10), nil, false},
		{"zero budget", budget(0), nil, true},
		{"negative budget", budget(-1), nil, true},
		{"disable >= 1", nil, disable(1), false},
		{"disable >= 1 (3)", nil, disable(3), false},
		{"disable 0", nil, disable(0), true},
		{"disable negative", nil, disable(-2), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateCronGuardrails(tc.budget, tc.disable)
			if (err != nil) != tc.wantErr {
				t.Fatalf("validateCronGuardrails = %v, wantErr = %v", err, tc.wantErr)
			}
		})
	}
}

func TestValidateCronPrecheckURL(t *testing.T) {
	if err := validateCronPrecheckURL(""); err != nil {
		t.Fatalf("empty precheck must be valid: %v", err)
	}
	if err := validateCronPrecheckURL("https://ops.example.com/ready"); err != nil {
		t.Fatalf("https precheck must be valid: %v", err)
	}
	if err := validateCronPrecheckURL("http://internal:8080/readyz"); err != nil {
		t.Fatalf("http precheck must be valid: %v", err)
	}
	for _, bad := range []string{"ftp://x/y", "not a url", "/relative/only"} {
		if err := validateCronPrecheckURL(bad); err == nil {
			t.Fatalf("precheck %q must be rejected", bad)
		}
	}
}
