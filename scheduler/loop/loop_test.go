package loop

// In-memory Store double + scripted loop tests (no DB): the §8 pass
// semantics — provision, supervise, idle-kill, reap — against the
// FakeProvider and fixture routers.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/solti-oss/solti/internal/cost"
	"github.com/solti-oss/solti/internal/metrics"
	"github.com/solti-oss/solti/internal/provider/compute"
	"github.com/solti-oss/solti/internal/provider/router"
	"github.com/solti-oss/solti/internal/vmtoken"
)

type memStore struct {
	mu       sync.Mutex
	sessions map[string]SessionRow
	events   []struct{ id, kind string }

	// §9 cron state (see cron_test.go for the method set).
	cronDefs       map[string]*CronDefRow
	cronRuns       map[string]*CronRunRow
	cronRunOrder   []string
	volumes        map[string]VolumeRow
	volumeSessions map[string]string // volume id → last_session_id
	volumeCron     map[string]string // volume id → cron session id (persistent)
	workspaceOf    map[string]json.RawMessage
	skipReasons    map[string]string // skipped run id → §9.4 skip_reason

	// W14 §9.5 double state.
	runSummaries map[string]json.RawMessage
	projectNames map[string]string
	digestDays   map[string]bool
	nextInsert   int
}

func newMemStore(sess ...SessionRow) *memStore {
	m := &memStore{sessions: map[string]SessionRow{}}
	for _, s := range sess {
		m.sessions[s.ID] = s
	}
	return m
}

func (m *memStore) ClaimScheduled(ctx context.Context, limit int) ([]SessionRow, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var ids []string
	for id, s := range m.sessions {
		if s.State == StateScheduled {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	if len(ids) > limit {
		ids = ids[:limit]
	}
	out := []SessionRow{}
	for _, id := range ids {
		s := m.sessions[id]
		s.State = StateProvisioning
		now := time.Now()
		s.DispatchedAt = &now
		m.sessions[id] = s
		out = append(out, s)
	}
	return out, nil
}

func (m *memStore) ReleaseClaim(_ context.Context, id string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[id]
	if !ok || s.State != StateProvisioning || len(s.VM) > 0 {
		return false, nil
	}
	s.State = StateScheduled
	s.DispatchedAt = nil
	m.sessions[id] = s
	return true, nil
}

func (m *memStore) ByState(_ context.Context, states []string, limit int) ([]SessionRow, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	want := map[string]bool{}
	for _, s := range states {
		want[s] = true
	}
	var ids []string
	for id, s := range m.sessions {
		if want[s.State] {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	if len(ids) > limit {
		ids = ids[:limit]
	}
	out := []SessionRow{}
	for _, id := range ids {
		out = append(out, m.sessions[id])
	}
	return out, nil
}

func (m *memStore) Get(_ context.Context, id string) (SessionRow, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[id]
	if !ok {
		return SessionRow{}, ErrNotFound
	}
	return s, nil
}

func (m *memStore) UpdateVM(_ context.Context, id string, vm VMRefJSON) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[id]
	if !ok {
		return ErrNotFound
	}
	raw, _ := json.Marshal(vm)
	s.VM = raw
	m.sessions[id] = s
	return nil
}

func (m *memStore) Transition(_ context.Context, id string, from []string, to string, setErr string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[id]
	if !ok {
		return false, ErrNotFound
	}
	for _, f := range from {
		if s.State == f {
			s.State = to
			if setErr != "" {
				e := setErr
				s.Error = &e
			}
			if to == StateCompleted || to == StateFailed || to == StateCanceled {
				now := time.Now()
				s.FinishedAt = &now
			}
			m.sessions[id] = s
			return true, nil
		}
	}
	return false, nil
}

func (m *memStore) SetIdleSince(_ context.Context, id string, since *time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[id]
	if !ok {
		return ErrNotFound
	}
	s.IdleSince = since
	m.sessions[id] = s
	return nil
}

func (m *memStore) SetCostEstimate(_ context.Context, id string, estimate json.RawMessage) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[id]
	if !ok {
		return ErrNotFound
	}
	s.CostEstimate = estimate
	m.sessions[id] = s
	return nil
}

func (m *memStore) AppendEvent(_ context.Context, id, kind string, _ any) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.events = append(m.events, struct{ id, kind string }{id, kind})
	return nil
}

func (m *memStore) SessionsByVMIDs(_ context.Context, providerIDs []string) (map[string]SessionRow, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	want := map[string]bool{}
	for _, p := range providerIDs {
		want[p] = true
	}
	out := map[string]SessionRow{}
	for _, s := range m.sessions {
		var vm VMRefJSON
		if len(s.VM) > 0 {
			_ = json.Unmarshal(s.VM, &vm)
		}
		if want[vm.ProviderID] && vm.ProviderID != "" {
			out[vm.ProviderID] = s
		}
	}
	return out, nil
}

func (m *memStore) eventKinds(id string) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for _, e := range m.events {
		if e.id == id {
			out = append(out, e.kind)
		}
	}
	return out
}

// fakeEstimator satisfies the §11 seam (VM estimate + W12 token cost:
// $0.01/VM-hour, $1 per 1M tokens regardless of category).
type fakeEstimator struct{}

func (fakeEstimator) EstimateFor(_ context.Context, _ compute.ProviderName, _ string, _ bool) (cost.Estimate, error) {
	return cost.Estimate{USDPerHour: 0.01, Source: "bundled"}, nil
}

func (fakeEstimator) CostForTokens(_ context.Context, _, _ string, usage cost.TokenUsage) (cost.TokenCost, error) {
	perM := float64(usage.Input+usage.Output+usage.CacheRead+usage.CacheWrite) / 1e6
	return cost.TokenCost{Total: perM, Source: "fake", Matched: true}, nil
}

// countingBackend counts mints (asserts the §7.2 token issuance).
type countingBackend struct {
	inner vmtoken.Backend
	mints int
}

func (c *countingBackend) Upsert(ctx context.Context, sessionID string, hash []byte, exp time.Time) error {
	c.mints++
	return c.inner.Upsert(ctx, sessionID, hash, exp)
}
func (c *countingBackend) Get(ctx context.Context, hash []byte) (vmtoken.Record, error) {
	return c.inner.Get(ctx, hash)
}
func (c *countingBackend) Burn(ctx context.Context, id string, at time.Time, bound []byte) error {
	return c.inner.Burn(ctx, id, at, bound)
}

func newTestLoop(store Store, prov compute.ComputeProvider) (*Loop, *countingBackend) {
	backend := &countingBackend{inner: vmtoken.NewMemoryBackend()}
	l := &Loop{
		Store:     store,
		Compute:   prov,
		Router:    router.NewFixedRegionSpotRouter(compute.GCP, "us-central1", true, &zoneStub{FakeProvider: compute.NewFakeProvider(compute.GCP), zones: []string{"us-central1-a"}}),
		Tokens:    vmtoken.NewStore(backend),
		Cost:      fakeEstimator{},
		Metrics:   metrics.New(),
		Log:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		Cloud:     "gcp",
		Region:    "us-central1",
		ProjectID: "proj-test",
		DiskGB:    50,
		ImageMode: "stock",
		APIURL:    "https://api.test",
	}
	return l, backend
}

func TestProvisionPassEndToEnd(t *testing.T) {
	store := newMemStore(SessionRow{ID: "sess-aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", ProjectID: "p", State: StateScheduled,
		Template: json.RawMessage(`{"prompt":"hi","image":"agent:1","env":{},"timeout_seconds":3600}`)})
	prov := compute.NewFakeProvider(compute.GCP)
	l, backend := newTestLoop(store, prov)
	l.Baker = &stockBakerStub{}

	l.ProvisionPass(context.Background(), 10)

	sess, err := store.Get(context.Background(), sessID(t, store))
	if err != nil {
		t.Fatalf("Get error = %v", err)
	}
	if sess.State != StateProvisioning {
		t.Fatalf("state = %q, want provisioning", sess.State)
	}
	var vm VMRefJSON
	if err := json.Unmarshal(sess.VM, &vm); err != nil {
		t.Fatalf("vm json = %q", string(sess.VM))
	}
	if vm.ProviderID == "" || vm.Zone != "us-central1-a" || !vm.Spot {
		t.Fatalf("vm = %+v", vm)
	}
	if prov.Count() != 1 {
		t.Fatalf("fake VM count = %d", prov.Count())
	}
	// §7.2: exactly one single-use token was minted for the session.
	if backend.mints != 1 {
		t.Fatalf("vm token mints = %d, want 1", backend.mints)
	}
	// §11: cost estimate attached.
	if len(sess.CostEstimate) == 0 {
		t.Fatal("cost_estimate missing")
	}
	// Events recorded.
	if !contains(store.eventKinds(sess.ID), "provisioned") {
		t.Fatalf("events = %v", store.eventKinds(sess.ID))
	}
}

func TestSupervisePassProvisioningToBooting(t *testing.T) {
	sess := SessionRow{ID: "sess-bbbb", ProjectID: "p", State: StateProvisioning,
		Template: json.RawMessage(`{}`),
		VM:       json.RawMessage(`{"provider":"gcp","provider_id":"fake-gcp-1","zone":"us-central1-a","region":"us-central1"}`)}
	store := newMemStore(sess)
	prov := compute.NewFakeProvider(compute.GCP)
	prov.AddVM("fake-gcp-1", nil)
	prov.SetState("fake-gcp-1", compute.StateRunning)
	l, _ := newTestLoop(store, prov)
	l.Baker = &stockBakerStub{}

	l.SupervisePass(context.Background())
	got, _ := store.Get(context.Background(), "sess-bbbb")
	if got.State != StateBooting {
		t.Fatalf("state = %q, want booting", got.State)
	}
}

func TestSupervisePassVanishedVMFailsSession(t *testing.T) {
	sess := SessionRow{ID: "sess-vanished", ProjectID: "p", State: StateProvisioning,
		Template: json.RawMessage(`{}`),
		VM:       json.RawMessage(`{"provider":"gcp","provider_id":"never-existed","zone":"us-central1-a","region":"us-central1"}`)}
	store := newMemStore(sess)
	prov := compute.NewFakeProvider(compute.GCP) // empty: Status → ErrVMNotFound
	l, _ := newTestLoop(store, prov)
	l.Baker = &stockBakerStub{}
	l.SupervisePass(context.Background())
	got, _ := store.Get(context.Background(), "sess-vanished")
	if got.State != StateFailed {
		t.Fatalf("state = %q, want failed (vm vanished)", got.State)
	}
}

func TestSupervisePassTeardownLandsCompleted(t *testing.T) {
	sess := SessionRow{ID: "sess-cccc", ProjectID: "p", State: StateTearingDown,
		Template: json.RawMessage(`{}`),
		VM:       json.RawMessage(`{"provider":"gcp","provider_id":"fake-gcp-2","zone":"us-central1-a","region":"us-central1"}`)}
	store := newMemStore(sess)
	prov := compute.NewFakeProvider(compute.GCP)
	l, _ := newTestLoop(store, prov)
	l.Baker = &stockBakerStub{}

	l.SupervisePass(context.Background())
	got, _ := store.Get(context.Background(), "sess-cccc")
	if got.State != StateCompleted {
		t.Fatalf("state = %q, want completed", got.State)
	}
	if prov.Count() != 0 {
		t.Fatalf("fake VM count = %d, want 0 (idempotent teardown)", prov.Count())
	}
	// Idempotency (§3.2): re-running the pass must not error even though
	// the VM is gone.
	l.SupervisePass(context.Background())
}

func TestIdleKillAfterFifteenMinutes(t *testing.T) {
	now := time.Now()
	sess := SessionRow{ID: "sess-dddd", ProjectID: "p", State: StateRunning,
		Template:       json.RawMessage(`{}`),
		IdleSince:      ptrTime(now.Add(-16 * time.Minute)),
		StartedAt:      ptrTime(now.Add(-2 * time.Hour)),
		TimeoutSeconds: 3600}
	store := newMemStore(sess)
	l, _ := newTestLoop(store, compute.NewFakeProvider(compute.GCP))
	l.Baker = &stockBakerStub{}
	l.Now = func() time.Time { return now }

	l.IdleKillPass(context.Background())
	got, _ := store.Get(context.Background(), "sess-dddd")
	if got.State != StateTearingDown {
		t.Fatalf("state = %q, want tearing_down (15m no-viewer idle kill, §8)", got.State)
	}

	// turn_running suppression (§9.1): idle 16 min but mid-turn → no kill.
	sess2 := SessionRow{ID: "sess-eeee", ProjectID: "p", State: StateTurnRunning,
		Template: json.RawMessage(`{}`), IdleSince: ptrTime(now.Add(-16 * time.Minute))}
	store2 := newMemStore(sess2)
	l2, _ := newTestLoop(store2, compute.NewFakeProvider(compute.GCP))
	l2.Baker = &stockBakerStub{}
	l2.Now = func() time.Time { return now }
	l2.IdleKillPass(context.Background())
	got2, _ := store2.Get(context.Background(), "sess-eeee")
	if got2.State != StateTurnRunning {
		t.Fatalf("turn_running session killed; state = %q", got2.State)
	}

	// Fresh idle session (1 min) survives.
	sess3 := SessionRow{ID: "sess-ffff", ProjectID: "p", State: StateRunning,
		Template: json.RawMessage(`{}`), IdleSince: ptrTime(now.Add(-1 * time.Minute))}
	store3 := newMemStore(sess3)
	l3, _ := newTestLoop(store3, compute.NewFakeProvider(compute.GCP))
	l3.Baker = &stockBakerStub{}
	l3.Now = func() time.Time { return now }
	l3.IdleKillPass(context.Background())
	got3, _ := store3.Get(context.Background(), "sess-ffff")
	if got3.State != StateRunning {
		t.Fatalf("fresh session killed; state = %q", got3.State)
	}
}

func TestSessionTimeoutLandsTearingDown(t *testing.T) {
	now := time.Now()
	sess := SessionRow{ID: "sess-gggg", ProjectID: "p", State: StateRunning,
		Template:       json.RawMessage(`{"timeout_seconds":60}`),
		StartedAt:      ptrTime(now.Add(-2 * time.Hour)),
		TimeoutSeconds: 60}
	store := newMemStore(sess)
	l, _ := newTestLoop(store, compute.NewFakeProvider(compute.GCP))
	l.Baker = &stockBakerStub{}
	l.Now = func() time.Time { return now }
	l.IdleKillPass(context.Background())
	got, _ := store.Get(context.Background(), "sess-gggg")
	if got.State != StateTearingDown {
		t.Fatalf("state = %q, want tearing_down (timeout)", got.State)
	}
}

func TestReapPassTearsDownOrphans(t *testing.T) {
	// A VM exists in the provider but its session row is terminal.
	sess := SessionRow{ID: "sess-hhhh", ProjectID: "p", State: StateFailed,
		Template: json.RawMessage(`{}`),
		VM:       json.RawMessage(`{"provider":"gcp","provider_id":"fake-gcp-3","zone":"us-central1-a","region":"us-central1"}`)}
	store := newMemStore(sess)
	prov := compute.NewFakeProvider(compute.GCP)
	// Recreate the orphan VM inside the fake with the recorded provider id.
	prov.AddVM("fake-gcp-3", map[string]string{"solti_managed": "true"})
	l, _ := newTestLoop(store, prov)
	l.Baker = &stockBakerStub{}

	l.ReapPass(context.Background())
	if prov.Count() != 0 {
		t.Fatalf("orphan not reaped; fake VM count = %d", prov.Count())
	}
	if !contains(store.eventKinds("sess-hhhh"), "orphan_reaped") {
		t.Fatalf("events = %v", store.eventKinds("sess-hhhh"))
	}

	// A live session's VM must NOT be reaped.
	sess2 := SessionRow{ID: "sess-iiii", ProjectID: "p", State: StateRunning,
		Template: json.RawMessage(`{}`),
		VM:       json.RawMessage(`{"provider":"gcp","provider_id":"fake-gcp-4","zone":"us-central1-a","region":"us-central1"}`)}
	store2 := newMemStore(sess2)
	prov2 := compute.NewFakeProvider(compute.GCP)
	prov2.AddVM("fake-gcp-4", map[string]string{"solti_managed": "true"})
	l2, _ := newTestLoop(store2, prov2)
	l2.Baker = &stockBakerStub{}
	l2.ReapPass(context.Background())
	if prov2.Count() != 1 {
		t.Fatal("live session's VM was reaped")
	}
}

func TestProvisionFailureLandsFailed(t *testing.T) {
	store := newMemStore(SessionRow{ID: "sess-jjjj", ProjectID: "p", State: StateScheduled,
		Template: json.RawMessage(`{}`)})
	prov := compute.NewFakeProvider(compute.GCP)
	prov.FailProvision = fmt.Errorf("zone exhausted")
	l, _ := newTestLoop(store, prov)
	l.Baker = &stockBakerStub{}

	l.ProvisionPass(context.Background(), 10)
	got, _ := store.Get(context.Background(), "sess-jjjj")
	if got.State != StateFailed {
		t.Fatalf("state = %q, want failed", got.State)
	}
	if got.Error == nil || !strings.Contains(*got.Error, "zone exhausted") {
		t.Fatalf("error = %v", got.Error)
	}
}

func TestUserDataCarriesTokenOnly(t *testing.T) {
	// §7.2: the payload built by the provisioner contains the API URL +
	// token + region hint, nothing else secret.
	store := newMemStore(SessionRow{ID: "sess-kkkk", ProjectID: "p", State: StateScheduled,
		Template: json.RawMessage(`{}`)})
	prov := compute.NewFakeProvider(compute.GCP)
	var captured compute.VMSpec
	spied := &spyProvider{inner: prov, capture: &captured}
	l, _ := newTestLoop(store, spied)
	l.Baker = &stockBakerStub{}
	l.ProvisionPass(context.Background(), 10)
	if !strings.Contains(string(captured.UserData), "/internal/vm/bootstrap") {
		t.Fatal("user-data missing bootstrap pull")
	}
	if strings.Contains(string(captured.UserData), "Bearer sk_") {
		t.Fatal("user-data leaks an sk_ key")
	}
}

type spyProvider struct {
	inner   compute.ComputeProvider
	capture *compute.VMSpec
}

func (s *spyProvider) Name() compute.ProviderName { return s.inner.Name() }
func (s *spyProvider) Provision(ctx context.Context, spec compute.VMSpec) (compute.VMRef, error) {
	*s.capture = spec
	return s.inner.Provision(ctx, spec)
}
func (s *spyProvider) Status(ctx context.Context, ref compute.VMRef) (compute.VMState, error) {
	return s.inner.Status(ctx, ref)
}
func (s *spyProvider) Teardown(ctx context.Context, ref compute.VMRef) error {
	return s.inner.Teardown(ctx, ref)
}
func (s *spyProvider) ListOrphans(ctx context.Context, labels map[string]string) ([]compute.VMRef, error) {
	return s.inner.ListOrphans(ctx, labels)
}

type stockBakerStub struct{}

func (stockBakerStub) Bake(_ context.Context, _ compute.BakeRequest) (string, error) {
	return "", fmt.Errorf("not used in tests")
}
func (stockBakerStub) StockImage(_ context.Context, _ string) (string, error) {
	return "projects/ubuntu-os-cloud/global/images/family/ubuntu-2404-lts-amd64", nil
}

type zoneStub struct {
	*compute.FakeProvider
	zones []string
}

func (z *zoneStub) ListZones(_ context.Context, _ string) ([]string, error) { return z.zones, nil }

func sessID(t *testing.T, store Store) string {
	t.Helper()
	rows, err := store.ByState(context.Background(), []string{StateProvisioning, StateFailed}, 10)
	if err != nil || len(rows) == 0 {
		t.Fatalf("no claimed session: %v", err)
	}
	return rows[0].ID
}

func ptrTime(t time.Time) *time.Time { return &t }

func contains(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}
