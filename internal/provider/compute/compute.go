// Package compute defines the ComputeProvider and ImageBaker contracts
// (solti-oss spec §3.2) plus the fixture-grade fakes and per-cloud
// placeholders used by contract tests and the scheduler. Implementations:
// internal/provider/gcp (real, ambient ADC), the aws/azure stubs here
// (error paths only — no AWS/Azure SDK calls in this repo yet).
package compute

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// ProviderName identifies the single cloud a deployment targets (§3).
type ProviderName string // "gcp" | "aws" | "azure"

// Supported provider names.
const (
	GCP   ProviderName = "gcp"
	AWS   ProviderName = "aws"
	Azure ProviderName = "azure"
)

// VMSize describes a requested machine shape.
type VMSize struct {
	Family   string // e.g. "e2-standard-2", "m6i.large", "D2s_v3"
	VCPU     int
	MemGB    int
	GPUType  string // "" | "a100" | "l4" | ...
	GPUCount int
}

// VMSpec is a full provisioning request. UserData carries the §7.2
// payload (cloud-init for AWS/Azure, startup-script for GCP) — it is the
// ONLY credential channel: no inbound ports, no port 22 anywhere.
type VMSpec struct {
	SessionID string
	Name      string
	Region    string
	Zone      string // resolved by PlacementRouter (§3.5)
	Size      VMSize
	Spot      bool
	DiskGB    int
	ImageRef  string // baked family or stock image ref (§7.4)
	UserData  []byte // cloud-init (AWS/Azure) or startup-script (GCP) payload
	Labels    map[string]string
	TTL       time.Duration
}

// VMRef identifies a provisioned VM inside the provider.
type VMRef struct {
	Provider   ProviderName
	ProviderID string
	Zone       string
	Region     string
	// MetadataID is the OPTIONAL provider metadata-server instance id
	// (GCP numeric instance id; AWS i-... equals ProviderID). §7.2 token
	// binding compares the VM's metadata-server-fetched id against this
	// value; empty means "compare ProviderID" (single-identifier
	// providers).
	MetadataID string
}

// VMState is the provider-side lifecycle state.
type VMState string // "provisioning"|"running"|"terminated"|"error"

// Supported VM states.
const (
	StateProvisioning VMState = "provisioning"
	StateRunning      VMState = "running"
	StateTerminated   VMState = "terminated"
	StateError        VMState = "error"
)

// Errors surfaced by providers; callers (scheduler, API) match on these
// instead of provider-specific strings.
var (
	// ErrVMNotFound means the referenced VM no longer exists; Teardown
	// MUST treat it as success (idempotent teardown, §3.2).
	ErrVMNotFound = errors.New("compute: vm not found")
	// ErrProviderUnavailable means the cloud API could not be reached or
	// rejected the request for infrastructure reasons.
	ErrProviderUnavailable = errors.New("compute: provider unavailable")
	// ErrNotImplemented marks a provider stub whose real implementation
	// lands in a later workstream (aws/azure contract-test stubs, §13
	// G-PROV: gcp live, aws/azure via contract tests only).
	ErrNotImplemented = errors.New("compute: provider not implemented")
)

// ComputeProvider is the §3.2 contract. Implementations authenticate via
// the host's attached identity only (GCP SA/ADC, AWS instance profile /
// IRSA, Azure managed identity) — never static stored cloud keys.
type ComputeProvider interface {
	Name() ProviderName
	Provision(ctx context.Context, spec VMSpec) (VMRef, error)
	Status(ctx context.Context, ref VMRef) (VMState, error)
	// Teardown is idempotent; it must succeed on an already-deleted VM.
	Teardown(ctx context.Context, ref VMRef) error
	// ListOrphans returns VMs carrying all of the given labels — the
	// reaper's input (§8).
	ListOrphans(ctx context.Context, labels map[string]string) ([]VMRef, error)
}

// BakeRequest is the `solti bake-image` input (§7.4).
type BakeRequest struct {
	Region    string
	ProjectID string // provider-specific host project id (AWS account / Azure tenant id)
	Family    string // image family to produce, e.g. solti-worker-1.2.3
	Vars      map[string]string
}

// ImageBaker backs `solti bake-image` (§7.4); implemented per cloud.
type ImageBaker interface {
	Bake(ctx context.Context, req BakeRequest) (ImageRef string, err error)
	// StockImage resolves the Ubuntu 24.04 ref per region (zero-bake
	// fallback, §7.4).
	StockImage(ctx context.Context, region string) (ImageRef string, err error)
}

// CapacityProbe is an OPTIONAL interface a ComputeProvider may implement
// to expose a per-zone spot capacity signal. §3.5 wants the fixed-region
// router to prefer the strongest zone when the signal is available and
// fall back to round-robin over healthy zones otherwise. GCP exposes no
// public spot-score API today, so the GCP provider does not implement
// this yet — the router takes the round-robin path.
type CapacityProbe interface {
	SpotCapacity(ctx context.Context, region string, size VMSize) (map[string]float64, error)
}

// NotImplemented is the shared placeholder provider for clouds whose
// real implementation lands later (G-PROV: aws/azure are exercised via
// contract tests with fakes, never live cloud calls).
type NotImplemented struct{ name ProviderName }

// NewNotImplemented builds the placeholder for the named cloud.
func NewNotImplemented(name ProviderName) *NotImplemented { return &NotImplemented{name: name} }

// FakeBaker is the ImageBaker for fake-cloud e2e deployments (G-PACK
// harness): stock refs resolve deterministically, Bake is a no-op.
type FakeBaker struct{}

// Bake implements ImageBaker.
func (FakeBaker) Bake(_ context.Context, req BakeRequest) (string, error) {
	return fmt.Sprintf("fake-image/%s", req.Family), nil
}

// StockImage implements ImageBaker (§7.4 stock fallback ref).
func (FakeBaker) StockImage(_ context.Context, region string) (string, error) {
	return fmt.Sprintf("fake-image/ubuntu-24.04@%s", region), nil
}

// Name reports the placeholder's cloud.
func (n *NotImplemented) Name() ProviderName { return n.name }

// Provision always fails with ErrNotImplemented.
func (n *NotImplemented) Provision(_ context.Context, _ VMSpec) (VMRef, error) {
	return VMRef{}, fmt.Errorf("%w: %s", ErrNotImplemented, n.name)
}

// Status always fails with ErrNotImplemented.
func (n *NotImplemented) Status(_ context.Context, _ VMRef) (VMState, error) {
	return "", fmt.Errorf("%w: %s", ErrNotImplemented, n.name)
}

// Teardown always fails with ErrNotImplemented.
func (n *NotImplemented) Teardown(_ context.Context, _ VMRef) error {
	return fmt.Errorf("%w: %s", ErrNotImplemented, n.name)
}

// ListOrphans always fails with ErrNotImplemented.
func (n *NotImplemented) ListOrphans(_ context.Context, _ map[string]string) ([]VMRef, error) {
	return nil, fmt.Errorf("%w: %s", ErrNotImplemented, n.name)
}
