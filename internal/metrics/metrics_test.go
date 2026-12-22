package metrics

import (
	"net/http/httptest"
	"strings"
	"testing"
)

func TestMetricsExpose(t *testing.T) {
	s := New()
	s.SessionTransitions.WithLabelValues("scheduled", "provisioning").Inc()
	s.SchedulerTicks.Inc()
	s.SchedulerTickHists.WithLabelValues("provision").Observe(0.05)
	s.VMProvision.WithLabelValues("gcp", "ok").Inc()
	s.VMTokensIssued.Inc()
	s.VMBootstraps.WithLabelValues("ok").Inc()
	s.VMCallbacks.WithLabelValues("heartbeat", "ok").Inc()
	s.HTTPRequests.WithLabelValues("POST", "/v1/agent-sessions", "201").Inc()

	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	body := rec.Body.String()
	for _, want := range []string{
		"solti_session_transitions_total",
		"solti_scheduler_ticks_total 1",
		"solti_vm_provisions_total{provider=\"gcp\",result=\"ok\"} 1",
		"solti_vm_tokens_issued_total 1",
		"solti_vm_bootstrap_requests_total{result=\"ok\"} 1",
		"solti_vm_callbacks_total{endpoint=\"heartbeat\",result=\"ok\"} 1",
		"solti_http_requests_total",
		"go_goroutines",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("metrics body missing %q", want)
		}
	}
}
