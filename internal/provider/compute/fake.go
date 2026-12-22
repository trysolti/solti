package compute

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"sync"
	"time"
)

// FakeProvider is a scriptable in-memory ComputeProvider for contract
// tests and scheduler unit tests (G-PROV "envtest-grade contract tests"
// for aws/azure; no cloud calls anywhere). Zero-value readiness: build
// with NewFakeProvider.
type FakeProvider struct {
	name ProviderName

	mu  sync.Mutex
	vms map[string]*fakeVM
	seq int
	// FailProvision, when non-nil, makes every Provision return it.
	FailProvision error
	// FailTeardown, when non-nil, makes Teardown return it (scripted
	// error path).
	FailTeardown error
	// SinkURL is the e2e fake-VM hook (fake-VM agent loop on k3s): when
	// set, Provision POSTs the recorded spec (incl. the §7.2 user-data
	// payload with the one-time token) to this URL — a fake VM "receives"
	// its user-data the way a real cloud delivers it, and the harness
	// drives soltivm-init from the capture. Empty (the default, and the
	// production default) = no sink traffic; never set outside e2e.
	SinkURL string
}

type fakeVM struct {
	ref       VMRef
	state     VMState
	labels    map[string]string
	createdAt time.Time
}

// NewFakeProvider builds a fake for the named cloud.
func NewFakeProvider(name ProviderName) *FakeProvider {
	return &FakeProvider{name: name, vms: map[string]*fakeVM{}}
}

// ListZones implements the router.ZoneLister capability for fake
// deployments (the §3.5 shortlist; two deterministic zones).
func (f *FakeProvider) ListZones(_ context.Context, region string) ([]string, error) {
	return []string{region + "-a", region + "-b"}, nil
}

// Name reports the fake's cloud.
func (f *FakeProvider) Name() ProviderName { return f.name }

// Provision records a VM in state Provisioning keyed by spec.Name.
func (f *FakeProvider) Provision(_ context.Context, spec VMSpec) (VMRef, error) {
	if f.FailProvision != nil {
		return VMRef{}, f.FailProvision
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seq++
	id := fmt.Sprintf("fake-%s-%d", f.name, f.seq)
	ref := VMRef{Provider: f.name, ProviderID: id, Zone: spec.Zone, Region: spec.Region}
	f.vms[id] = &fakeVM{ref: ref, state: StateProvisioning, labels: copyLabels(spec.Labels), createdAt: time.Now()}
	sink := f.SinkURL
	f.mu.Unlock()
	if sink != "" {
		f.deliverUserData(sink, id, spec)
	}
	f.mu.Lock()
	return ref, nil
}

// deliverUserData POSTs the recorded spec to the e2e sink (best-effort,
// logged on failure — a sink hiccup must not fail provisioning).
func (f *FakeProvider) deliverUserData(sink, providerID string, spec VMSpec) {
	body, err := json.Marshal(map[string]any{
		"provider_id": providerID,
		"session_id":  spec.SessionID,
		"name":        spec.Name,
		"user_data":   string(spec.UserData),
	})
	if err != nil {
		return
	}
	req, err := http.NewRequest(http.MethodPost, sink, bytes.NewReader(body))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		log.Printf("fake-provider: user-data sink %s unreachable: %v", sink, err)
		return
	}
	_ = resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		log.Printf("fake-provider: user-data sink %s answered HTTP %d", sink, resp.StatusCode)
	}
}

// Status reports the recorded state; unknown VMs yield ErrVMNotFound.
// Provisioning fake VMs auto-advance to RUNNING after 5 seconds —
// real providers always converge (a provision either finishes or
// fails), so a stuck-forever fake would misrepresent the §8 supervise
// semantics in e2e deployments.
func (f *FakeProvider) Status(_ context.Context, ref VMRef) (VMState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	vm, ok := f.vms[ref.ProviderID]
	if !ok {
		return "", ErrVMNotFound
	}
	if vm.state == StateProvisioning && time.Since(vm.createdAt) > fakeProvisionLag {
		vm.state = StateRunning
	}
	return vm.state, nil
}

// fakeProvisionLag is how long a fresh fake VM stays in Provisioning.
const fakeProvisionLag = 5 * time.Second

// Teardown removes the VM; missing VMs succeed (idempotent, §3.2).
func (f *FakeProvider) Teardown(_ context.Context, ref VMRef) error {
	if f.FailTeardown != nil {
		return f.FailTeardown
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.vms, ref.ProviderID)
	return nil
}

// ListOrphans returns VMs carrying ALL the given labels.
func (f *FakeProvider) ListOrphans(_ context.Context, labels map[string]string) ([]VMRef, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var refs []VMRef
	for _, vm := range f.vms {
		if hasAllLabels(vm.labels, labels) {
			refs = append(refs, vm.ref)
		}
	}
	return refs, nil
}

// SetState mutates a fake VM's state (test seam).
func (f *FakeProvider) SetState(providerID string, state VMState) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if vm, ok := f.vms[providerID]; ok {
		vm.state = state
	}
}

// AddVM inserts a fake VM with a FIXED provider id (test seam: the
// scheduler references provider ids recorded in agent_sessions.vm).
func (f *FakeProvider) AddVM(providerID string, labels map[string]string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.vms[providerID] = &fakeVM{
		ref:    VMRef{Provider: f.name, ProviderID: providerID},
		state:  StateRunning,
		labels: copyLabels(labels),
	}
}

// Count reports how many fake VMs exist (test seam).
func (f *FakeProvider) Count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.vms)
}

func copyLabels(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func hasAllLabels(have, want map[string]string) bool {
	for k, v := range want {
		if have[k] != v {
			return false
		}
	}
	return true
}
