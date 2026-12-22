package gateway

// Room state machine and the §7.3/§10.2 relay: one room per session,
// at most one worker, N viewers; frames relay local↔local and across
// pods through the redisx.Bus bridge (channel gw:tunnel:{sessionID}).

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/solti-oss/solti/internal/redisx"
)

// bridgeMsg is the §10.2 envelope (see the package doc).
type bridgeMsg struct {
	O string `json:"o"`           // origin pod id
	D string `json:"d"`           // vw | wv | vc | wj | wg
	B bool   `json:"b,omitempty"` // payload is binary
	P string `json:"p,omitempty"` // base64 payload
	C int    `json:"c,omitempty"` // pod-local viewer count (d=vc)
}

// Bridge directions.
const (
	dirViewerToWorker = "vw"
	dirWorkerToViewer = "wv"
	dirViewerCount    = "vc"
	dirWorkerJoined   = "wj"
	dirWorkerGone     = "wg"
)

// heldFrame is a viewer→worker payload buffered until a worker
// attaches (held-message buffer).
type heldFrame struct {
	payload []byte
	binary  bool
	at      time.Time
}

type room struct {
	gw *Gateway
	id string

	mu            sync.Mutex
	worker        *conn
	viewers       map[*conn]struct{}
	held          []heldFrame
	remoteViewers map[string]int       // pod → viewer count (other pods)
	remoteStamp   map[string]time.Time // last vc publish per pod
	remoteWorkers map[string]time.Time // pod → last wj stamp (exactly-once held-frame rule, §10.2)
	closed        bool
	closeOnce     sync.Once

	cancelSub context.CancelFunc
	subCh     <-chan redisx.BusMessage // nil when no bridge
}

func (g *Gateway) newRoom(id string) *room {
	r := &room{
		gw:            g,
		id:            id,
		viewers:       map[*conn]struct{}{},
		remoteViewers: map[string]int{},
		remoteStamp:   map[string]time.Time{},
		remoteWorkers: map[string]time.Time{},
	}
	if g.cfg.Bus != nil {
		ctx, cancel := context.WithCancel(context.Background())
		ch, err := g.cfg.Bus.Subscribe(ctx, TunnelChannel(id))
		if err == nil {
			r.cancelSub = cancel
			r.subCh = ch
			go r.pumpBus(ctx)
		} else {
			cancel()
			g.log.Warn("bridge subscribe failed; local-only room", "session", id, "err", err)
		}
	}
	go r.refreshLoop()
	return r
}

func (r *room) empty() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.worker == nil && len(r.viewers) == 0
}

// close tears the room down (idempotent).
func (r *room) close(reason string) {
	r.closeOnce.Do(func() {
		r.mu.Lock()
		r.closed = true
		worker := r.worker
		viewers := make([]*conn, 0, len(r.viewers))
		for v := range r.viewers {
			viewers = append(viewers, v)
		}
		r.worker = nil
		r.viewers = map[*conn]struct{}{}
		r.held = nil
		cancel := r.cancelSub
		r.cancelSub = nil
		r.mu.Unlock()

		if cancel != nil {
			cancel()
		}
		if worker != nil {
			worker.shutdown()
		}
		for _, v := range viewers {
			v.shutdown()
		}
		r.gw.log.Info("room closed", "session", r.id, "reason", reason)
	})
}

// --- WS connection plumbing ---

func (c *conn) shutdown() {
	c.closeOnce.Do(func() {
		close(c.done)
		_ = c.ws.SetReadDeadline(time.Now().Add(time.Second))
		_ = c.ws.Close()
	})
}

// writer pumps outbound messages until the connection is shut down
// (done closed; send is never closed so deliveries never race it).
func (c *conn) writer() {
	ticker := time.NewTicker(pingPeriod)
	defer ticker.Stop()
	for {
		select {
		case <-c.done:
			return
		case msg := <-c.send:
			_ = c.ws.SetWriteDeadline(time.Now().Add(writeWait))
			if msg.binary {
				if err := c.ws.WriteMessage(websocket.BinaryMessage, msg.payload); err != nil {
					return
				}
			} else {
				if err := c.ws.WriteMessage(websocket.TextMessage, msg.payload); err != nil {
					return
				}
			}
		case <-ticker.C:
			_ = c.ws.SetWriteDeadline(time.Now().Add(writeWait))
			if err := c.ws.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		}
	}
}

// reader pumps inbound frames into the room relay until error/close.
func (c *conn) reader() {
	defer c.leave()
	c.ws.SetReadLimit(wsReadLimit)
	_ = c.ws.SetReadDeadline(time.Now().Add(pongWait))
	c.ws.SetPongHandler(func(string) error {
		return c.ws.SetReadDeadline(time.Now().Add(pongWait))
	})
	for {
		msgType, payload, err := c.ws.ReadMessage()
		if err != nil {
			return
		}
		c.room.relay(c, payload, msgType == websocket.BinaryMessage)
	}
}

// join registers the connection and starts its pumps.
func (c *conn) join() {
	c.room.attach(c)
	go c.writer()
	go c.reader()
}

func (c *conn) leave() {
	c.room.detach(c)
}

// --- attach/detach ---

func (r *room) attach(c *conn) {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		c.shutdown()
		return
	}
	if c.kind == "worker" {
		old := r.worker
		r.worker = c
		r.mu.Unlock()
		if old != nil {
			old.shutdown()
		}
		// Drain the held buffer to the freshly attached worker and tell
		// the other pods (their held frames should flow here too, §10.2).
		r.drainHeldLocal()
		r.publishBridge(bridgeMsg{O: r.gw.cfg.Origin, D: dirWorkerJoined})
		r.pushViewerCount()
		r.gw.met.GatewayWorkers.Inc()
		// §9.1 cron prompt auto-dispatch (tunnel connect = worker attach).
		if r.gw.cfg.Dispatcher != nil {
			go r.deliverCronDispatch(c)
		}
		r.gw.log.Info("worker attached", "session", r.id)
		return
	}
	r.viewers[c] = struct{}{}
	r.mu.Unlock()
	r.gw.met.GatewayViewers.Inc()
	// Viewer presence feeds the §8 idle-kill via the worker heartbeat
	// (§7.3): the worker mirrors our viewer count into its callbacks.
	r.pushViewerCount()
	r.publishBridge(bridgeMsg{O: r.gw.cfg.Origin, D: dirViewerCount, C: r.localViewerCount()})
	r.gw.log.Info("viewer attached", "session", r.id)
}

func (r *room) detach(c *conn) {
	r.mu.Lock()
	if c.kind == "worker" {
		if r.worker == c {
			r.worker = nil
			r.mu.Unlock()
			r.gw.met.GatewayWorkers.Dec()
			// Tell local viewers, then remote pods (their viewers).
			r.notifyViewersWorkerGone()
			r.publishBridge(bridgeMsg{O: r.gw.cfg.Origin, D: dirWorkerGone})
			r.gw.log.Info("worker detached", "session", r.id)
		} else {
			r.mu.Unlock()
		}
	} else {
		delete(r.viewers, c)
		r.mu.Unlock()
		r.gw.met.GatewayViewers.Dec()
		r.pushViewerCount()
		r.publishBridge(bridgeMsg{O: r.gw.cfg.Origin, D: dirViewerCount, C: r.localViewerCount()})
	}
	c.shutdown()
	r.gw.dropRoom(r.id)
}

// --- relay (§7.3) ---

// relay routes one inbound payload. Control frames ("solti" JSON)
// are gateway-issued only: inbound control-shaped payloads from either
// side are dropped so a client can never forge viewer counts or
// worker_gone signals.
func (r *room) relay(from *conn, payload []byte, binary bool) {
	if isControl(payload) {
		return
	}
	if from.kind == "worker" {
		// wv: worker → all viewers (local + bridged; fan-out, never held,
		// so the exactly-once dual-carrier hazard does not apply here).
		r.sendViewers(payload, binary)
		r.publishBridge(bridgeMsg{O: r.gw.cfg.Origin, D: dirWorkerToViewer, B: binary, P: b64(payload)})
		r.gw.met.GatewayFrames.WithLabelValues(dirWorkerToViewer).Inc()
		return
	}
	// vw: viewer → the worker — single-carrier (§10.2 exactly-once): the
	// frame is delivered locally, bridged live to a known remote worker,
	// or held — exactly ONE of the three, so no frame can arrive twice.
	// W4's double carrier (hold AND publish) raced the held copy against
	// the live copy landing after a worker attach and delivered the
	// frame twice.
	r.sendWorkerOnce(payload, binary)
	r.gw.met.GatewayFrames.WithLabelValues(dirViewerToWorker).Inc()
}

// sendWorkerOnce routes a viewer→worker frame through exactly one
// carrier (§10.2 exactly-once, see relay):
//
//  1. a local worker → delivered in-process (it IS the session's only
//     worker; no bridge traffic),
//  2. a worker known to be alive on another pod (recent wj, no wg) →
//     bridged live ONLY — that pod's room is already subscribed to the
//     bridge channel (it subscribed before publishing wj), so the
//     frame cannot be missed,
//  3. no worker anywhere → held ONLY (held-message buffer, §7.3); the
//     origin's dirWorkerJoined handler replays it when a worker
//     attaches.
//
// A failed bridge publish falls back to holding (never drops).
func (r *room) sendWorkerOnce(payload []byte, binary bool) {
	r.mu.Lock()
	if r.worker != nil {
		deliver(r.worker, payload, binary)
		r.mu.Unlock()
		return
	}
	remoteAlive := r.remoteWorkerAliveLocked()
	r.mu.Unlock()
	if remoteAlive {
		err := r.publishBridge(bridgeMsg{O: r.gw.cfg.Origin, D: dirViewerToWorker, B: binary, P: b64(payload)})
		if err == nil {
			return
		}
		// Bridge failure: fall back to the held buffer so a later worker
		// attach still receives the frame.
	}
	r.hold(payload, binary)
}

// remoteWorkerAliveLocked reports whether some pod has a live worker
// (wj within BridgeStale, wg clears). Caller holds r.mu.
func (r *room) remoteWorkerAliveLocked() bool {
	now := r.gw.now()
	for pod, stamp := range r.remoteWorkers {
		if now.Sub(stamp) > r.gw.cfg.BridgeStale {
			delete(r.remoteWorkers, pod)
		}
	}
	return len(r.remoteWorkers) > 0
}

// hold appends the frame to the held-message buffer (bounded, oldest
// dropped, §7.3). Exactly-once rule: hold is ONLY used when the frame
// is not being and will not be bridged by this path.
func (r *room) hold(payload []byte, binary bool) {
	r.mu.Lock()
	if len(r.held) >= r.gw.cfg.HeldMax {
		r.held = r.held[1:]
	}
	r.held = append(r.held, heldFrame{payload: append([]byte(nil), payload...), binary: binary, at: r.gw.now()})
	r.gw.met.GatewayHeldFrames.Set(float64(len(r.held)))
	r.mu.Unlock()
}

func deliver(c *conn, payload []byte, binary bool) {
	c.deliver(outbound{payload: append([]byte(nil), payload...), binary: binary})
}

func (r *room) sendViewers(payload []byte, binary bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for v := range r.viewers {
		deliver(v, payload, binary)
	}
}

func (r *room) notifyViewersWorkerGone() {
	ctrl := []byte(`{"solti":"worker_gone"}`)
	r.mu.Lock()
	defer r.mu.Unlock()
	for v := range r.viewers {
		deliver(v, ctrl, false)
	}
}

// drainHeldLocal flushes held frames to the just-attached local worker
// (the held copies' ONLY carrier — they were never bridged, §10.2
// exactly-once).
func (r *room) drainHeldLocal() {
	r.mu.Lock()
	held := r.held
	r.held = nil
	worker := r.worker
	r.mu.Unlock()
	r.gw.met.GatewayHeldFrames.Set(0)
	if worker == nil {
		return
	}
	for _, f := range held {
		if r.gw.now().Sub(f.at) <= r.gw.cfg.HeldTTL {
			deliver(worker, f.payload, f.binary)
		}
	}
}

// --- viewer counting (§8 idle-kill feed) ---

func (r *room) localViewerCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.viewers)
}

// totalViewerCount = local viewers + live remote pods' viewers
// (§10.2: any pod can host viewers).
func (r *room) totalViewerCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	total := len(r.viewers)
	now := r.gw.now()
	for pod, n := range r.remoteViewers {
		if stamp, ok := r.remoteStamp[pod]; ok && now.Sub(stamp) <= r.gw.cfg.BridgeStale {
			total += n
		}
	}
	return total
}

// pushViewerCount sends the control frame {"solti":"viewers","count"}
// to the local worker (mirrored into the §7.3 heartbeat → §8 idle-kill).
func (r *room) pushViewerCount() {
	r.mu.Lock()
	worker := r.worker
	r.mu.Unlock()
	if worker == nil {
		return
	}
	deliver(worker, marshalViewerCount(r.totalViewerCount()), false)
}

func marshalViewerCount(n int) []byte {
	b, _ := json.Marshal(struct {
		Solti string `json:"solti"`
		Count int    `json:"count"`
	}{Solti: "viewers", Count: n})
	return b
}

// refreshLoop re-publishes the pod-local viewer count while the room is
// alive, so remote pods' staleness windows stay fed. While a LOCAL
// worker is attached it also re-announces the worker join: the wj
// freshness feeds remote pods' exactly-once carrier decision (§10.2),
// and a silently dead worker pod stops refreshing within BridgeStale.
// Repeat wj receipts replay only still-held frames (normally none), so
// re-announcing cannot duplicate deliveries.
func (r *room) refreshLoop() {
	ticker := time.NewTicker(viewerCountRefresh)
	defer ticker.Stop()
	for range ticker.C {
		r.mu.Lock()
		closed := r.closed
		hasParticipants := r.worker != nil || len(r.viewers) > 0
		hasWorker := r.worker != nil
		r.mu.Unlock()
		if closed || !hasParticipants {
			return
		}
		if r.gw.cfg.Bus != nil {
			r.publishBridge(bridgeMsg{O: r.gw.cfg.Origin, D: dirViewerCount, C: r.localViewerCount()})
			if hasWorker {
				r.publishBridge(bridgeMsg{O: r.gw.cfg.Origin, D: dirWorkerJoined})
			}
		}
	}
}

// --- §10.2 bridge ---

func (r *room) publishBridge(msg bridgeMsg) error {
	if r.gw.cfg.Bus == nil {
		return nil
	}
	raw, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	if err := r.gw.cfg.Bus.Publish(context.Background(), TunnelChannel(r.id), raw); err != nil {
		r.gw.met.GatewayBridgeMsgs.WithLabelValues("error").Inc()
		r.gw.log.Warn("bridge publish failed", "session", r.id, "err", err)
		return err
	}
	r.gw.met.GatewayBridgeMsgs.WithLabelValues(msg.D).Inc()
	return nil
}

// pumpBus consumes bridge messages for the room's channel (§10.2).
func (r *room) pumpBus(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case m, ok := <-r.subCh:
			if !ok {
				return
			}
			r.handleBridge(m.Payload)
		}
	}
}

func (r *room) handleBridge(raw []byte) {
	var msg bridgeMsg
	if err := json.Unmarshal(raw, &msg); err != nil || msg.O == "" || msg.O == r.gw.cfg.Origin {
		return // foreign channel noise or our own echo
	}
	switch msg.D {
	case dirViewerToWorker:
		payload, err := b64decode(msg.P)
		if err != nil || isControl(payload) {
			return
		}
		r.mu.Lock()
		worker := r.worker
		r.mu.Unlock()
		if worker != nil {
			deliver(worker, payload, msg.B)
			r.gw.met.GatewayBridgeMsgs.WithLabelValues(dirViewerToWorker + "-in").Inc()
		}
		// No local worker: the origin pod is holding the frame; the wj
		// drain covers a later worker attach.
	case dirWorkerToViewer:
		payload, err := b64decode(msg.P)
		if err != nil {
			return
		}
		r.sendViewers(payload, msg.B)
		r.gw.met.GatewayBridgeMsgs.WithLabelValues(dirWorkerToViewer + "-in").Inc()
	case dirViewerCount:
		r.mu.Lock()
		r.remoteViewers[msg.O] = msg.C
		r.remoteStamp[msg.O] = r.gw.now()
		worker := r.worker
		r.mu.Unlock()
		if worker != nil {
			deliver(worker, marshalViewerCount(r.totalViewerCount()), false)
		}
	case dirWorkerJoined:
		// A worker attached on another pod: record its presence (new
		// viewer frames now bridge live to it instead of being held),
		// then replay our held frames — their ONLY carrier, so the
		// exactly-once rule holds. Our viewer count must also be
		// re-announced (the worker's pod may never have seen our earlier
		// vc publishes).
		r.mu.Lock()
		r.remoteWorkers[msg.O] = r.gw.now()
		held := r.held
		r.held = nil
		localViewers := len(r.viewers)
		r.mu.Unlock()
		r.gw.met.GatewayHeldFrames.Set(0)
		now := r.gw.now()
		for _, f := range held {
			if now.Sub(f.at) <= r.gw.cfg.HeldTTL {
				r.publishBridge(bridgeMsg{O: r.gw.cfg.Origin, D: dirViewerToWorker, B: f.binary, P: b64(f.payload)})
			}
		}
		if localViewers > 0 {
			r.publishBridge(bridgeMsg{O: r.gw.cfg.Origin, D: dirViewerCount, C: localViewers})
		}
	case dirWorkerGone:
		r.mu.Lock()
		delete(r.remoteWorkers, msg.O)
		r.mu.Unlock()
		r.notifyViewersWorkerGone()
	}
}

// --- helpers ---

// isControl reports whether a text payload is a gateway control frame
// ("solti" JSON key — see the package doc): {"solti":…}.
func isControl(payload []byte) bool {
	return len(payload) >= 9 && payload[0] == '{' &&
		string(payload[1:8]) == `"solti"` && payload[8] == ':'
}

func b64(p []byte) string { return base64.StdEncoding.EncodeToString(p) }

func b64decode(s string) ([]byte, error) { return base64.StdEncoding.DecodeString(s) }
