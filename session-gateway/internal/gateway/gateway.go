// Package gateway implements the solti-session-gateway surface
// (solti-oss spec §7.3, §10.2): the outbound-only worker tunnel
// (GET /tunnel, Bearer tunnel_join token from the §7.2 bootstrap
// bundle), the live human viewer relay (GET /view, Bearer access JWT),
// viewer counting feeding the §8 idle-kill semantics (control frames
// to the worker, which mirrors the count into its §7.3 heartbeats), a
// held-message buffer for viewer frames that arrive before the worker
// attaches, and the §10.2 Redis Pub/Sub cross-pod bridge over channel
// `gw:tunnel:{sessionID}` so a viewer WebSocket on pod A reaches the
// worker tunnel on pod B.
//
// Wire protocol:
//
//   - Payload frames are relayed verbatim between worker and viewers
//     (text and binary preserved).
//   - Gateway→worker control frames are JSON text objects carrying the
//     "solti" key: {"solti":"viewers","count":N},
//     {"solti":"worker_gone"}, and the §9.1 cron prompt auto-dispatch
//     {"solti":"dispatch","prompt":…,"run_id":…} delivered when the
//     worker attaches to a cron-linked session's room. The agent
//     runtime relays only non-"solti" frames to the session process.
//     Control frames are never relayed
//     to viewers.
//   - Bridge envelope (JSON, channel gw:tunnel:{sessionID}):
//     {"o":"<origin>","d":"vw|wv|vc|wj|wg","b":<binary?>,"p":"<b64>",
//     "c":<viewer count for d=vc>} where vw = viewer→worker payload,
//     wv = worker→viewer payload, vc = pod-local viewer-count publish,
//     wj = worker joined (held-frame drain request + exactly-once
//     carrier feed), wg = worker gone.
//
// Exactly-once viewer→worker relay (§10.2): a viewer frame has exactly
// ONE carrier — delivered to the local worker, bridged live to a pod
// with a known-live worker (fed by wj freshness, cleared by wg), or
// held in the held-message buffer until a worker attach replays it.
// The W4 double carrier (hold AND publish) raced the held copy against
// the late-arriving live copy after a worker attach and delivered the
// frame twice; with a single carrier there is no duplicate to dedupe.
// Repeated wj receipts replay only still-held frames, so the periodic
// wj re-announce (refreshLoop) cannot double-deliver.
package gateway

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	coreauth "github.com/solti-oss/solti/internal/auth"
	"github.com/solti-oss/solti/internal/metrics"
	"github.com/solti-oss/solti/internal/redisx"
)

// Tunnel / view WS paths (§7.3).
const (
	PathTunnel = "/tunnel"
	PathView   = "/view"
)

// Bridge channel naming (§7.3/§10.2).
func TunnelChannel(sessionID string) string { return "gw:tunnel:" + sessionID }

// Defaults for the held-message buffer and bridge staleness.
const (
	DefaultHeldTTL     = 60 * time.Second
	DefaultHeldMax     = 128
	DefaultBridgeStale = 30 * time.Second
	// Viewer-count refresh cadence while viewers are attached (keeps
	// remote pods' counts alive; stale remote counts expire after
	// DefaultBridgeStale).
	viewerCountRefresh = 10 * time.Second
	// wsReadLimit bounds a single tunnel frame (terminal buffers can be
	// large; 1 MiB is generous).
	wsReadLimit = 1 << 20
	// writeWait / pongWait bound WS liveness.
	writeWait  = 10 * time.Second
	pongWait   = 60 * time.Second
	pingPeriod = 25 * time.Second
)

// ErrNoSecret marks a Gateway built without the §4 JWT secret.
var ErrNoSecret = errors.New("gateway: SOLTI_JWT_SECRET is required (fail closed, §12)")

// Config builds a Gateway.
type Config struct {
	// JWTSecret is the shared §4 HS256 secret (SOLTI_JWT_SECRET). The
	// gateway refuses tunnel/view handshakes without it.
	JWTSecret []byte
	// Bus is the §10.2 bridge transport (RedisBus in production, nil =
	// local-only single pod).
	Bus redisx.Bus
	// Dispatcher is the optional §9.1 prompt auto-dispatch resolver
	// (APIDispatcher in production; nil = dispatch disabled). On worker
	// attach the gateway asks the API whether the session is a
	// cron-linked one with a pending prompt and delivers the
	// solti:dispatch control frame — no human viewer required.
	Dispatcher Dispatcher
	// Origin identifies this pod in bridge envelopes (defaults to
	// hostname).
	Origin string
	// HeldTTL / HeldMax bound the held-message buffer per session.
	HeldTTL time.Duration
	HeldMax int
	// BridgeStale is the age after which a remote pod's viewer count is
	// forgotten.
	BridgeStale time.Duration
	// Metrics instruments the §12 surface (nil = new set).
	Metrics *metrics.Set
	// Log receives structured events.
	Log *slog.Logger
	// Now is the clock seam (tests).
	Now func() time.Time
}

// Gateway is the solti-session-gateway core.
type Gateway struct {
	cfg    Config
	tokens *coreauth.TokenIssuer
	log    *slog.Logger
	now    func() time.Time
	met    *metrics.Set

	mu    sync.Mutex
	rooms map[string]*room

	upgrader websocket.Upgrader
}

// New builds the Gateway; fails closed without a JWT secret (§12).
func New(cfg Config) (*Gateway, error) {
	if len(cfg.JWTSecret) < 32 {
		return nil, ErrNoSecret
	}
	tokens, err := coreauth.NewTokenIssuer(cfg.JWTSecret)
	if err != nil {
		return nil, fmt.Errorf("gateway: token issuer: %w", err)
	}
	if cfg.HeldTTL <= 0 {
		cfg.HeldTTL = DefaultHeldTTL
	}
	if cfg.HeldMax <= 0 {
		cfg.HeldMax = DefaultHeldMax
	}
	if cfg.BridgeStale <= 0 {
		cfg.BridgeStale = DefaultBridgeStale
	}
	if cfg.Metrics == nil {
		cfg.Metrics = metrics.New()
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	if cfg.Origin == "" {
		cfg.Origin = hostname()
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Gateway{
		cfg:    cfg,
		tokens: tokens,
		log:    cfg.Log,
		now:    cfg.Now,
		met:    cfg.Metrics,
		rooms:  map[string]*room{},
	}, nil
}

// Mux returns the gateway HTTP surface (§12): /tunnel, /view,
// /healthz, /readyz, /metrics.
func (g *Gateway) Mux() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	mux.Handle("GET /metrics", g.met.Handler())
	mux.HandleFunc("GET /tunnel", g.handleTunnel)
	mux.HandleFunc("GET /view", g.handleView)
	return mux
}

// Close tears all rooms down (drains WS connections).
func (g *Gateway) Close() {
	g.mu.Lock()
	defer g.mu.Unlock()
	for id, r := range g.rooms {
		r.close("gateway shutting down")
		delete(g.rooms, id)
	}
}

// --- auth (§7.2 bundle tokens + §4 viewer JWTs) ---

// bearerOrQuery extracts the bearer token from the Authorization
// header, falling back to ?token= (browser WebSocket clients cannot
// set headers; the query fallback is documented — access logs on the
// ingress see the token in single-tenant self-host deployments).
func bearerOrQuery(r *http.Request) string {
	h := r.Header.Get("Authorization")
	const prefix = "Bearer "
	if len(h) > len(prefix) && h[:len(prefix)] == prefix {
		return h[len(prefix):]
	}
	return r.URL.Query().Get("token")
}

// verifyJoin verifies the tunnel join token (typ=tunnel_join, §7.2
// bundle) and returns its subject: the agent-session id, which names
// the room.
func (g *Gateway) verifyJoin(token string) (string, error) {
	return g.tokens.VerifySessionScoped(token, coreauth.TunnelJoinTokenType)
}

// verifyViewer verifies the viewer's §4 access JWT and returns the
// user id. Session-level org/project scoping is enforced by the API;
// the gateway checks token authenticity (single-tenant self-host, §5.3
// one-org deployments).
func (g *Gateway) verifyViewer(token string) (string, error) {
	return g.tokens.VerifyAccess(token)
}

func (g *Gateway) rejectWS(w http.ResponseWriter, _ *http.Request, code int, msg string) {
	g.met.GatewayWSAuthRejects.Inc()
	http.Error(w, msg, code)
}

// --- room registry ---

func (g *Gateway) roomFor(sessionID string) *room {
	g.mu.Lock()
	defer g.mu.Unlock()
	r, ok := g.rooms[sessionID]
	if !ok {
		r = g.newRoom(sessionID)
		g.rooms[sessionID] = r
		g.met.GatewayRooms.Set(float64(len(g.rooms)))
	}
	return r
}

func (g *Gateway) dropRoom(sessionID string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if r, ok := g.rooms[sessionID]; ok && r.empty() {
		r.close("room empty")
		delete(g.rooms, sessionID)
		g.met.GatewayRooms.Set(float64(len(g.rooms)))
	}
}

func hostname() string {
	h, err := os.Hostname()
	if err != nil {
		return "gateway-unknown"
	}
	return h
}

// outbound is one message queued to a WS connection.
type outbound struct {
	payload []byte
	binary  bool
}

// conn is one established tunnel endpoint (worker or viewer).
// Shutdown closes done (never send — sends would race the writer);
// the writer exits on done and the channel is garbage-collected.
type conn struct {
	ws   *websocket.Conn
	send chan outbound
	done chan struct{}
	room *room
	kind string // "worker" | "viewer"

	closeOnce sync.Once
}

// deliver queues one outbound frame; false = the connection is closing
// or its reader is too slow (tunnel frames are live-only: drop, never
// block the room).
func (c *conn) deliver(o outbound) bool {
	select {
	case <-c.done:
		return false
	case c.send <- o:
		return true
	default:
		return false
	}
}
