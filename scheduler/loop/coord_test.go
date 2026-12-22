package loop

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"

	"github.com/solti-oss/solti/internal/provider/compute"
	"github.com/solti-oss/solti/internal/redisx"
)

// §8 multi-replica coordination: cooldowns and locks release (or skip)
// claims through the Redis coordination layer. Coord nil = fail-open
// straight-through behavior (covered by the W3 loop tests).
func newRedisCoord(t *testing.T) *redisx.Coordination {
	t.Helper()
	mr := miniredis.RunT(t)
	c, err := redisx.New("redis://" + mr.Addr())
	if err != nil {
		t.Fatalf("redis: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c.Coordination(nil)
}

func coordSession(id string) SessionRow {
	return SessionRow{ID: id, ProjectID: "p", State: StateScheduled,
		Template: json.RawMessage(`{"prompt":"hi","image":"agent:1","env":{},"timeout_seconds":3600}`)}
}

func TestProvisionPassSizeCooldownReleasesClaim(t *testing.T) {
	store := newMemStore(coordSession("sess-coord-0001"), coordSession("sess-coord-0002"))
	prov := compute.NewFakeProvider(compute.GCP)
	l, _ := newTestLoop(store, prov)
	l.Baker = &stockBakerStub{}
	l.Coord = newRedisCoord(t)
	l.SizeCooldown = time.Minute
	l.ProvisionCooldown = time.Minute

	// One pass: both sessions claimed; the size cooldown lets the first
	// through and blocks the second (same default family/region).
	l.ProvisionPass(context.Background(), 10)

	s1, err := store.Get(context.Background(), "sess-coord-0001")
	if err != nil {
		t.Fatal(err)
	}
	if s1.State != StateProvisioning {
		t.Fatalf("s1 state = %q, want provisioning (first claim passes)", s1.State)
	}
	s2, err := store.Get(context.Background(), "sess-coord-0002")
	if err != nil {
		t.Fatal(err)
	}
	if s2.State != StateScheduled {
		t.Fatalf("s2 state = %q, want scheduled (size cooldown released the claim)", s2.State)
	}
	if s2.DispatchedAt != nil {
		t.Fatal("released claim must clear dispatched_at")
	}
}

func TestProvisionPassHeldLockSkipsAndReleases(t *testing.T) {
	store := newMemStore(coordSession("sess-coord-0003"))
	prov := compute.NewFakeProvider(compute.GCP)
	l, _ := newTestLoop(store, prov)
	l.Baker = &stockBakerStub{}
	coord := newRedisCoord(t)
	l.Coord = coord

	// Another replica holds the provision lock.
	release, ok := coord.Acquire(context.Background(), "provision/sess-coord-0003", time.Minute)
	if !ok {
		t.Fatal("foreign lock acquisition failed")
	}
	defer release()

	l.ProvisionPass(context.Background(), 10)
	s, err := store.Get(context.Background(), "sess-coord-0003")
	if err != nil {
		t.Fatal(err)
	}
	if s.State != StateScheduled {
		t.Fatalf("state = %q, want scheduled (held lock releases the claim)", s.State)
	}
	if prov.Count() != 0 {
		t.Fatalf("fake VM count = %d, want 0", prov.Count())
	}
}

func TestProvisionCooldownPerSession(t *testing.T) {
	store := newMemStore(coordSession("sess-coord-0004"))
	prov := compute.NewFakeProvider(compute.GCP)
	l, _ := newTestLoop(store, prov)
	l.Baker = &stockBakerStub{}
	l.Coord = newRedisCoord(t)
	l.ProvisionCooldown = time.Minute

	l.ProvisionPass(context.Background(), 10)
	if prov.Count() != 1 {
		t.Fatalf("fake VM count = %d, want 1", prov.Count())
	}
	// Operator re-queues the session (simulating a re-schedule): the
	// per-session cooldown must release the claim instead of allowing
	// an immediate re-provision.
	store.mu.Lock()
	s := store.sessions["sess-coord-0004"]
	s.State = StateScheduled
	s.VM = nil
	s.DispatchedAt = nil
	store.sessions["sess-coord-0004"] = s
	store.mu.Unlock()

	l.ProvisionPass(context.Background(), 10)
	if prov.Count() != 1 {
		t.Fatalf("fake VM count after cooldown = %d, want 1 (cooldown must block)", prov.Count())
	}
	if got := mustState(t, store, "sess-coord-0004"); got != StateScheduled {
		t.Fatalf("state = %q, want scheduled (claim released)", got)
	}
}

func mustState(t *testing.T, store *memStore, id string) string {
	t.Helper()
	store.mu.Lock()
	defer store.mu.Unlock()
	s, ok := store.sessions[id]
	if !ok {
		t.Fatalf("session %s missing", id)
	}
	return s.State
}
