// Package registry defines the RegistryProvider contract (solti-oss spec
// §3.4). builtin is NOT an implementation here: it is the Compose/Helm
// bundled registry:2 exposed as oci (W4 packaging scope).
package registry

import (
	"context"
	"errors"
	"time"
)

// RegistryCreds are short-lived (≤60m, §3.4) pull credentials delivered
// inside the VM bootstrap bundle (§7.2).
type RegistryCreds struct {
	Username  string    `json:"username"`
	Password  string    `json:"password"`
	ExpiresAt time.Time `json:"expires_at"`
	Registry  string    `json:"registry"` // e.g. us-central1-docker.pkg.dev
}

// PullCredsTTL bounds issued pull credentials (§3.4: ≤60m).
const PullCredsTTL = 55 * time.Minute

// ErrNotImplemented marks provider stubs whose real implementation lands
// in a later workstream.
var ErrNotImplemented = errors.New("registry: provider not implemented")

// RegistryProvider is the §3.4 contract.
type RegistryProvider interface {
	Name() string // "gar" | "ecr" | "acr" | "oci"
	// Resolve returns the fully-qualified image ref for a session image.
	Resolve(ctx context.Context, projectID, image, tag string) (string, error)
	// PullCredentials returns short-lived pull creds for the VM bundle.
	PullCredentials(ctx context.Context, scope string) (RegistryCreds, error)
}
