// Package storage defines the StorageProvider contract (solti-oss spec
// §3.3). builtin is NOT an implementation here: it is the Compose/Helm
// bundled MinIO exposed as s3compat (W4 packaging scope).
package storage

import (
	"context"
	"errors"
	"time"
)

// Location points at a workspace root inside a bucket.
type Location struct {
	Bucket string `json:"bucket"`
	Prefix string `json:"prefix"`
}

// PresignTTL bounds presigned workspace URLs (short-lived by design).
const PresignTTL = time.Hour

// Errors surfaced by implementations.
var (
	// ErrPresignUnsupported means the ambient host identity cannot sign
	// URLs (e.g. local authorized_user credentials without a signing
	// service account); callers surface a clear configuration error.
	ErrPresignUnsupported  = errors.New("storage: presigning unsupported with the ambient credentials")
	ErrProviderUnavailable = errors.New("storage: provider unavailable")
)

// StorageProvider is the §3.3 contract. Implementations authenticate via
// the host's attached identity (ADC / instance profile / managed
// identity) — never static user keys.
type StorageProvider interface {
	Name() string // "gcs" | "s3" | "azblob" | "s3compat"
	// EnsureWorkspace resolves (creating if needed) the workspace root
	// for a project.
	EnsureWorkspace(ctx context.Context, projectID string) (Location, error)
	PresignPut(ctx context.Context, loc Location, key string, ttl time.Duration) (string, error)
	PresignGet(ctx context.Context, loc Location, key string, ttl time.Duration) (string, error)
	DeletePrefix(ctx context.Context, loc Location, prefix string) error
}
