// Postgres-backed project secret registry (project_secrets, W13):
// values are stored SEALED (secretsbox AES-256-GCM base64, §12); this
// store hands the sealed bytes to the broker, which unseals only the
// referenced names at dispatch (§7.6).

package broker

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// PGRegistry reads project_secrets over a pgx pool.
type PGRegistry struct {
	Pool *pgxpool.Pool
}

// NewPGRegistry builds the registry store.
func NewPGRegistry(pool *pgxpool.Pool) *PGRegistry { return &PGRegistry{Pool: pool} }

// Get implements RegistryStore: returns the sealed value + updated_at
// (the audit "version"). ErrMissingSecret when the name is absent.
func (r *PGRegistry) Get(ctx context.Context, projectID, name string) (string, time.Time, error) {
	var sealed []byte
	var updatedAt time.Time
	err := r.Pool.QueryRow(ctx, `
		SELECT sealed_value, updated_at FROM project_secrets
		WHERE project_id = $1 AND name = $2
	`, projectID, name).Scan(&sealed, &updatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", time.Time{}, &MissingSecretError{Store: StoreRegistry, Name: name}
	}
	if err != nil {
		return "", time.Time{}, err
	}
	return string(sealed), updatedAt, nil
}

// Exists reports whether the registry holds name (create-time reference
// validation; no unsealing).
func (r *PGRegistry) Exists(ctx context.Context, projectID, name string) (bool, error) {
	var ok bool
	err := r.Pool.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM project_secrets WHERE project_id = $1 AND name = $2)
	`, projectID, name).Scan(&ok)
	return ok, err
}
