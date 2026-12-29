// Package metrics provides the Prometheus instrumentation shared by all
// Go services (solti-oss spec §12: /healthz, /readyz, Prometheus /metrics
// on all Go services). Domain metrics cover the session lifecycle,
// scheduler ticks, VM provisioning and the §7.2/§7.3 VM paths.
package metrics

import (
	"net/http"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Set is the solti control-plane metric set. Register once per process.
type Set struct {
	registry *prometheus.Registry

	// Session lifecycle transitions (§7.1).
	SessionTransitions *prometheus.CounterVec
	// Scheduler tick loop (§8).
	SchedulerTicks     prometheus.Counter
	SchedulerTickHists *prometheus.HistogramVec
	// VM provisioning / teardown (§3.2, G-PROV).
	VMProvision prometheus.CounterVec
	VMTeardown  prometheus.CounterVec
	// §7.2/§7.3 VM paths.
	VMTokensIssued prometheus.Counter
	VMBootstraps   *prometheus.CounterVec
	VMCallbacks    *prometheus.CounterVec
	// HTTP requests served by the API.
	HTTPRequests *prometheus.CounterVec
	// Cron agent sessions (§9): spawns by trigger/result, forbid skips,
	// completion webhooks by result, W12 budget-guardrail stops (§9.4).
	CronSpawns   *prometheus.CounterVec
	CronSkips    prometheus.Counter
	CronWebhooks *prometheus.CounterVec
	BudgetStops  prometheus.Counter
	// W14 §9.5 daily project digests delivered.
	DigestsSent prometheus.Counter
	// Session-gateway tunnel surface (§7.3, §10.2): live rooms,
	// viewer/worker connections (tunnel-count metric for the HPA),
	// relayed frames, and the Redis bridge traffic.
	GatewayRooms         prometheus.Gauge
	GatewayViewers       prometheus.Gauge
	GatewayWorkers       prometheus.Gauge
	GatewayHeldFrames    prometheus.Gauge
	GatewayFrames        *prometheus.CounterVec
	GatewayBridgeMsgs    *prometheus.CounterVec
	GatewayWSAuthRejects prometheus.Counter
	// §9.1 cron prompt auto-dispatches delivered to workers.
	GatewayDispatches prometheus.Counter
}

// New builds and registers the metric set (includes Go runtime +
// process collectors; no per-request histograms until data demands them).
func New() *Set {
	reg := prometheus.NewRegistry()
	reg.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)
	s := &Set{registry: reg}

	s.SessionTransitions = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "solti_session_transitions_total",
		Help: "Agent session state transitions (§7.1).",
	}, []string{"from", "to"})
	s.SchedulerTicks = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "solti_scheduler_ticks_total",
		Help: "Scheduler tick loop iterations (§8).",
	})
	s.SchedulerTickHists = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "solti_scheduler_pass_seconds",
		Help:    "Duration of scheduler passes (provision/supervise/teardown/reap).",
		Buckets: prometheus.ExponentialBuckets(0.01, 2, 10),
	}, []string{"pass"})
	s.VMProvision = *prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "solti_vm_provisions_total",
		Help: "VM provisioning attempts by provider and result.",
	}, []string{"provider", "result"})
	s.VMTeardown = *prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "solti_vm_teardowns_total",
		Help: "VM teardown attempts by provider and result.",
	}, []string{"provider", "result"})
	s.VMTokensIssued = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "solti_vm_tokens_issued_total",
		Help: "SOLTI_VM_TOKEN issuances (§7.2).",
	})
	s.VMBootstraps = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "solti_vm_bootstrap_requests_total",
		Help: "One-time VM bootstrap pull attempts (§7.2) by result.",
	}, []string{"result"})
	s.VMCallbacks = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "solti_vm_callbacks_total",
		Help: "Outbound-only VM callback hits (§7.3) by endpoint and result.",
	}, []string{"endpoint", "result"})
	s.HTTPRequests = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "solti_http_requests_total",
		Help: "HTTP requests by method, route pattern and status.",
	}, []string{"method", "route", "status"})
	s.CronSpawns = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "solti_cron_spawns_total",
		Help: "Cron agent session spawns by trigger and result (§9.1).",
	}, []string{"trigger", "result"})
	s.CronSkips = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "solti_cron_skips_total",
		Help: "Cron ticks skipped by the forbid concurrency policy (§9.1).",
	})
	s.CronWebhooks = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "solti_cron_webhooks_total",
		Help: "Cron completion webhook deliveries by result (§9.1: ok|abandoned|error|skipped|firing).",
	}, []string{"result"})
	s.BudgetStops = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "solti_budget_stops_total",
		Help: "Sessions stopped by the budget guardrail at a turn boundary (§9.4, W12).",
	})
	s.DigestsSent = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "solti_digests_sent_total",
		Help: "Daily project digests delivered to the notification channels (§9.5, W14).",
	})
	s.GatewayRooms = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "solti_gateway_sessions",
		Help: "Live tunnel rooms (sessions with at least one participant, §7.3).",
	})
	s.GatewayViewers = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "solti_gateway_viewers",
		Help: "Live human viewer WebSocket connections (§7.3).",
	})
	s.GatewayWorkers = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "solti_gateway_workers",
		Help: "Live worker tunnel connections (§7.3; custom tunnel-count HPA metric, §10.2).",
	})
	s.GatewayHeldFrames = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "solti_gateway_held_frames",
		Help: "Viewer frames buffered while no worker is attached (held-message buffer).",
	})
	s.GatewayFrames = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "solti_gateway_frames_total",
		Help: "Relayed tunnel frames by direction (vw = viewer→worker, wv = worker→viewer).",
	}, []string{"direction"})
	s.GatewayBridgeMsgs = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "solti_gateway_bridge_messages_total",
		Help: "Redis Pub/Sub bridge messages (§10.2 gw:tunnel:{sessionID}) by direction.",
	}, []string{"direction"})
	s.GatewayDispatches = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "solti_gateway_dispatches_total",
		Help: "Cron prompt auto-dispatch frames delivered to workers on tunnel connect (§9.1).",
	})
	s.GatewayWSAuthRejects = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "solti_gateway_ws_auth_rejects_total",
		Help: "WebSocket handshakes rejected by token verification (§12).",
	})

	reg.MustRegister(
		s.SessionTransitions,
		s.SchedulerTicks,
		s.SchedulerTickHists,
		&s.VMProvision,
		&s.VMTeardown,
		s.VMTokensIssued,
		s.VMBootstraps,
		s.VMCallbacks,
		s.HTTPRequests,
		s.CronSpawns,
		s.CronSkips,
		s.CronWebhooks,
		s.DigestsSent,
		s.GatewayRooms,
		s.GatewayViewers,
		s.GatewayWorkers,
		s.GatewayHeldFrames,
		s.GatewayFrames,
		s.GatewayBridgeMsgs,
		s.GatewayWSAuthRejects,
		s.GatewayDispatches,
	)
	return s
}

// Handler serves /metrics.
func (s *Set) Handler() http.Handler {
	return promhttp.HandlerFor(s.registry, promhttp.HandlerOpts{})
}
