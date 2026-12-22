// §10.2 exactly-once held-frame regression tests (the W4 race fixed in
// change 003): a viewer→worker frame must have exactly ONE carrier —
// held, bridged live, or local delivery — so it can never arrive twice.
// The W4 double carrier (hold AND bridge-publish) raced the held copy
// against the late-arriving live copy after a remote worker attach and
// delivered held frames twice (~1-in-3 flake in
// TestGatewayCrossPodBridgeRealRedis). These tests schedule every
// bridge delivery deterministically through a gated bus.

package gateway

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/solti-oss/solti/internal/redisx"
)

// gatedBus is a Bus that queues publishes and delivers them only at
// Flush — the deterministic scheduler for the exactly-once tests.
type gatedBus struct {
	mu      sync.Mutex
	pending [][]byte
	subs    map[string][]chan redisx.BusMessage
	failPub error
}

func newGatedBus() *gatedBus {
	return &gatedBus{subs: map[string][]chan redisx.BusMessage{}}
}

func (b *gatedBus) Publish(_ context.Context, _ string, msg []byte) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.failPub != nil {
		return b.failPub
	}
	b.pending = append(b.pending, append([]byte(nil), msg...))
	return nil
}

func (b *gatedBus) Subscribe(ctx context.Context, channel string) (<-chan redisx.BusMessage, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	ch := make(chan redisx.BusMessage, 256)
	b.subs[channel] = append(b.subs[channel], ch)
	go func() {
		<-ctx.Done()
		b.mu.Lock()
		defer b.mu.Unlock()
		remaining := b.subs[channel][:0]
		for _, c := range b.subs[channel] {
			if c != ch {
				remaining = append(remaining, c)
			}
		}
		b.subs[channel] = remaining
	}()
	return ch, nil
}

// flush delivers every queued publish to the current subscribers and
// returns how many messages were delivered.
func (b *gatedBus) flush() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := len(b.pending)
	for _, raw := range b.pending {
		for _, ch := range b.subs[TunnelChannel(testExactSession)] {
			ch <- redisx.BusMessage{Channel: TunnelChannel(testExactSession), Payload: raw}
		}
	}
	b.pending = nil
	return n
}

// pendingDirection counts queued envelopes with the given direction.
func (b *gatedBus) pendingDirection(dir string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := 0
	for _, raw := range b.pending {
		var m struct {
			D string `json:"d"`
		}
		if json.Unmarshal(raw, &m) == nil && m.D == dir {
			n++
		}
	}
	return n
}

// pendingTotal reports the total queued count.
func (b *gatedBus) pendingTotal() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.pending)
}

const testExactSession = "sess-exactly-once-0001"

// waitFor waits until cond passes or the deadline expires.
func waitFor(t *testing.T, d time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestGatewayHeldFrameExactlyOnce(t *testing.T) {
	bus := newGatedBus()
	_, srvA, ti := newTestGateway(t, bus, "pod-a")
	_, srvB, _ := newTestGateway(t, bus, "pod-b")

	// 1. Viewer input with NO worker anywhere: the frame is HELD and
	// must NOT be bridged (single-carrier rule — this is the carrier
	// duplication that produced the W4 double delivery).
	viewer := dial(t, wsURL(srvA, PathView, "session="+testExactSession), accessToken(t, ti, "user-1"))
	writeFrame(t, viewer, []byte("held-once"), false)
	// The viewer-attach vc publish plus (possibly) the relay must have
	// been processed: wait for any queued traffic to settle.
	waitFor(t, 2*time.Second, func() bool { return bus.pendingTotal() > 0 })
	// Give the relay goroutine a bounded settle window, then assert no
	// vw copy exists on the bridge.
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		if bus.pendingDirection(dirViewerToWorker) > 0 {
			t.Fatalf("held frame was also bridged live (double carrier): %d vw pending", bus.pendingDirection(dirViewerToWorker))
		}
		time.Sleep(10 * time.Millisecond)
	}
	bus.flush()

	// 2. Worker attaches on pod B: wj flows, pod A replays the held
	// frame — its ONLY carrier — and the worker receives it exactly once.
	worker := dial(t, wsURL(srvB, PathTunnel, ""), joinToken(t, ti, testExactSession))
	waitFor(t, 2*time.Second, func() bool { return bus.pendingDirection(dirWorkerJoined) > 0 })
	bus.flush() // deliver wj to pod A
	waitFor(t, 2*time.Second, func() bool { return bus.pendingDirection(dirViewerToWorker) >= 1 })
	bus.flush() // deliver the replay to pod B

	// Drain: exactly one copy of held-once may arrive. Deterministic
	// proof: read one non-control frame (all bridge traffic already
	// flushed), then assert the bridge queue is empty — with no pending
	// vw envelopes and no held copies, a second delivery is impossible.
	_ = worker.SetReadDeadline(time.Now().Add(2 * time.Second))
	got := ""
	for {
		_, payload, err := worker.ReadMessage()
		if err != nil {
			t.Fatalf("worker never received the replayed held frame: %v", err)
		}
		if isControl(payload) {
			continue
		}
		got = string(payload)
		break
	}
	if got != "held-once" {
		t.Fatalf("worker received %q, want held-once", got)
	}
	if bus.pendingDirection(dirViewerToWorker) != 0 {
		t.Fatalf("bridge still holds %d vw envelopes — a second delivery would be possible (the W4 race)", bus.pendingDirection(dirViewerToWorker))
	}

	// 3. With the remote worker recorded (wj received), a new viewer
	// frame bridges live ONLY — and once.
	writeFrame(t, viewer, []byte("live-remote"), false)
	waitFor(t, 2*time.Second, func() bool { return bus.pendingDirection(dirViewerToWorker) == 1 })
	if n := bus.pendingDirection(dirViewerToWorker); n != 1 {
		t.Fatalf("live remote frame pending %d times, want 1", n)
	}
	bus.flush()
	if got, _ := readPayload(t, worker, 2*time.Second); string(got) != "live-remote" {
		t.Fatalf("worker got %q, want live-remote", got)
	}
	// No further copies possible: the bridge queue is empty.
	if bus.pendingDirection(dirViewerToWorker) != 0 {
		t.Fatalf("unexpected extra vw pending after live delivery")
	}
}

func TestGatewayHeldFrameExactlyOnceLocalAttach(t *testing.T) {
	bus := newGatedBus()
	_, srvA, ti := newTestGateway(t, bus, "pod-a")

	// Viewer on pod A holds a frame (no worker anywhere).
	viewer := dial(t, wsURL(srvA, PathView, "session="+testExactSession), accessToken(t, ti, "user-1"))
	writeFrame(t, viewer, []byte("held-local"), false)
	waitFor(t, 2*time.Second, func() bool { return bus.pendingTotal() > 0 })
	deadline := time.Now().Add(300 * time.Millisecond)
	for time.Now().Before(deadline) {
		if bus.pendingDirection(dirViewerToWorker) > 0 {
			t.Fatalf("held frame was also bridged (double carrier)")
		}
		time.Sleep(10 * time.Millisecond)
	}
	bus.flush()

	// The LOCAL worker attaches on pod A: drainHeldLocal delivers the
	// held frame in-process exactly once; no bridge copies exist.
	worker := dial(t, wsURL(srvA, PathTunnel, ""), joinToken(t, ti, testExactSession))
	waitFor(t, 2*time.Second, func() bool { return bus.pendingDirection(dirWorkerJoined) > 0 })
	if bus.pendingDirection(dirViewerToWorker) != 0 {
		t.Fatalf("local drain bridged held frames (%d vw pending)", bus.pendingDirection(dirViewerToWorker))
	}
	bus.flush() // deliver the wj to any other pods (none here) — nothing to replay
	_ = worker.SetReadDeadline(time.Now().Add(2 * time.Second))
	got := ""
	for {
		_, payload, err := worker.ReadMessage()
		if err != nil {
			t.Fatalf("worker never received the locally held frame: %v", err)
		}
		if isControl(payload) {
			continue
		}
		got = string(payload)
		break
	}
	if got != "held-local" {
		t.Fatalf("worker received %q, want held-local", got)
	}
	if bus.pendingDirection(dirViewerToWorker) != 0 {
		t.Fatalf("bridge holds %d vw envelopes after a local drain — a duplicate would be possible", bus.pendingDirection(dirViewerToWorker))
	}
}

func TestGatewayHeldFrameExactlyOncePublishFallback(t *testing.T) {
	bus := newGatedBus()
	_, srvA, ti := newTestGateway(t, bus, "pod-a")
	_, srvB, _ := newTestGateway(t, bus, "pod-b")

	// Establish a remote worker so pod A bridges live…
	worker := dial(t, wsURL(srvB, PathTunnel, ""), joinToken(t, ti, testExactSession))
	waitFor(t, 2*time.Second, func() bool { return bus.pendingDirection(dirWorkerJoined) > 0 })
	bus.flush()
	viewer := dial(t, wsURL(srvA, PathView, "session="+testExactSession), accessToken(t, ti, "user-1"))
	waitFor(t, 2*time.Second, func() bool { return bus.pendingTotal() > 0 })
	bus.flush()

	// …then break the bridge. The live publish fails and the frame must
	// fall back to the held buffer (never dropped).
	bus.mu.Lock()
	bus.failPub = context.DeadlineExceeded
	bus.mu.Unlock()
	writeFrame(t, viewer, []byte("fallback-held"), false)
	time.Sleep(100 * time.Millisecond)
	if n := bus.pendingDirection(dirViewerToWorker); n != 0 {
		t.Fatalf("failed publish still queued %d vw messages", n)
	}
	bus.mu.Lock()
	bus.failPub = nil
	bus.mu.Unlock()

	// A worker restart (fresh wj on pod B) replays the fallback-held
	// frame exactly once.
	_ = worker.Close()
	waitFor(t, 2*time.Second, func() bool {
		// wg from B clears the remote-worker record on A.
		return bus.pendingDirection(dirWorkerGone) > 0
	})
	bus.flush()
	worker2 := dial(t, wsURL(srvB, PathTunnel, ""), joinToken(t, ti, testExactSession))
	waitFor(t, 2*time.Second, func() bool { return bus.pendingDirection(dirWorkerJoined) >= 2 })
	bus.flush() // wj → pod A
	waitFor(t, 2*time.Second, func() bool { return bus.pendingDirection(dirViewerToWorker) >= 1 })
	bus.flush() // replay → pod B
	_ = worker2.SetReadDeadline(time.Now().Add(2 * time.Second))
	got := ""
	for {
		_, payload, err := worker2.ReadMessage()
		if err != nil {
			t.Fatalf("worker2 never received the fallback-held frame: %v", err)
		}
		if isControl(payload) {
			continue
		}
		got = string(payload)
		break
	}
	if got != "fallback-held" {
		t.Fatalf("worker2 received %q, want fallback-held", got)
	}
	if bus.pendingDirection(dirViewerToWorker) != 0 {
		t.Fatalf("bridge holds %d vw envelopes after replay — a duplicate would be possible", bus.pendingDirection(dirViewerToWorker))
	}
}
