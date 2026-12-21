package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/solti-oss/solti/api/internal/auth"
)

// Status is the outcome of Run (§5.2 semantics).
type Status string

const (
	// StatusApplied = first boot: all objects created.
	StatusApplied Status = "applied"
	// StatusSkipped = identical digest already applied: no-op.
	StatusSkipped Status = "skipped"
	// StatusReapplied = allow_reapply digest change: created missing
	// objects only (never deletes or overwrites).
	StatusReapplied Status = "reapplied"
)

// ErrDigestMismatch marks a changed digest without allow_reapply (§5.2
// fail-fast contract).
var ErrDigestMismatch = errors.New("bootstrap: declaration changed since first boot (set allow_reapply: true to create missing objects)")

// KeyResult describes a bootstrap API key outcome.
type KeyResult struct {
	ID        string
	Name      string
	Token     string // clear sk_ token; logged once, written to the artifact, never logged again
	Generated bool   // true when minted (vs pre-chosen via key_env)
}

// Result is the Run outcome.
type Result struct {
	Status    Status
	Digest    []byte
	UserID    string
	OrgID     string
	ProjectID string
	APIKey    *KeyResult
}

// Runner applies declarations against Postgres.
type Runner struct {
	// MintAPIKey and HashAPIKey are injectable for tests; production
	// wires the auth package primitives.
	MintAPIKey func() (string, []byte, error)
	Now        func() time.Time
}

// NewRunner wires the production dependencies.
func NewRunner() *Runner {
	return &Runner{
		MintAPIKey: func() (string, []byte, error) {
			token, hash, err := auth.MintAPIKey()
			return token, hash, err
		},
		Now: time.Now,
	}
}

// Run executes the §5.2 semantics inside a single transaction:
// identical digest → skip; changed digest → fail fast unless
// allow_reapply (then create-missing only); partial failure aborts and
// rolls back.
func (r *Runner) Run(ctx context.Context, pool interface {
	Begin(ctx context.Context) (pgx.Tx, error)
}, decl *Declaration, getenv func(string) string, logger *slog.Logger) (*Result, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("bootstrap: begin transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	digest := decl.Digest()
	res, err := r.apply(ctx, tx, decl, digest, getenv)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("bootstrap: commit: %w", err)
	}

	if res.APIKey != nil && res.APIKey.Generated {
		// §5.2: logged once at startup, written to the artifact, never
		// logged again.
		if logger != nil {
			logger.Info("bootstrap: generated api key (written to bootstrap-result; not logged again)",
				"key", res.APIKey.Token, "name", res.APIKey.Name)
		}
		if err := writeArtifact(getenv, decl, res); err != nil {
			return nil, err
		}
	}
	return res, nil
}

func (r *Runner) apply(ctx context.Context, tx pgx.Tx, decl *Declaration, digest []byte, getenv func(string) string) (*Result, error) {
	// Singleton digest guard; FOR UPDATE serializes concurrent boots.
	var existing []byte
	err := tx.QueryRow(ctx,
		`SELECT digest FROM bootstrap_state WHERE id = 1 FOR UPDATE`).Scan(&existing)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		// First boot.
	case err != nil:
		return nil, fmt.Errorf("bootstrap: read bootstrap_state: %w", err)
	case equalBytes(existing, digest):
		return &Result{Status: StatusSkipped, Digest: digest}, nil
	case !decl.AllowReapply:
		return nil, ErrDigestMismatch
	}
	status := StatusApplied
	if existing != nil {
		status = StatusReapplied
	}

	userID, err := r.upsertUser(ctx, tx, decl)
	if err != nil {
		return nil, err
	}
	orgID, err := r.upsertOrg(ctx, tx, decl)
	if err != nil {
		return nil, err
	}
	if err := r.ensureMembership(ctx, tx, orgID, userID); err != nil {
		return nil, err
	}
	projectID, err := r.upsertProject(ctx, tx, decl, orgID)
	if err != nil {
		return nil, err
	}

	res := &Result{Status: status, Digest: digest, UserID: userID, OrgID: orgID, ProjectID: projectID}

	// api_key block absent → skip entirely (§5.1).
	if decl.APIKey == nil {
		if err := r.recordDigest(ctx, tx, digest); err != nil {
			return nil, err
		}
		return res, nil
	}
	key, err := r.ensureAPIKey(ctx, tx, decl, orgID, userID, getenv)
	if err != nil {
		return nil, err
	}
	res.APIKey = key
	if err := r.recordDigest(ctx, tx, digest); err != nil {
		return nil, err
	}
	return res, nil
}

// recordDigest writes the singleton bootstrap_state row (§5.2) after all
// objects exist; the surrounding transaction makes the guard atomic with
// the created objects.
func (r *Runner) recordDigest(ctx context.Context, tx pgx.Tx, digest []byte) error {
	if _, err := tx.Exec(ctx,
		`INSERT INTO bootstrap_state (id, digest) VALUES (1, $1)
		 ON CONFLICT (id) DO UPDATE SET digest = EXCLUDED.digest, applied_at = now()`, digest); err != nil {
		return fmt.Errorf("bootstrap: record bootstrap_state: %w", err)
	}
	return nil
}

// upsertUser creates the user or, in reapply mode, reuses the existing
// row by email — never overwrites (§5.2).
func (r *Runner) upsertUser(ctx context.Context, tx pgx.Tx, decl *Declaration) (string, error) {
	var id string
	err := tx.QueryRow(ctx, `SELECT id FROM users WHERE email = $1`, decl.UserEmail).Scan(&id)
	switch {
	case err == nil:
		return id, nil
	case !errors.Is(err, pgx.ErrNoRows):
		return "", fmt.Errorf("bootstrap: lookup user: %w", err)
	}
	hash, err := auth.PasswordHash(decl.Password)
	if err != nil {
		return "", fmt.Errorf("bootstrap: hash password: %w", err)
	}
	err = tx.QueryRow(ctx,
		`INSERT INTO users (email, password_hash, display_name) VALUES ($1, $2, $3)
		 ON CONFLICT (email) DO UPDATE SET email = EXCLUDED.email RETURNING id`,
		decl.UserEmail, hash, displayNameOrNil(decl.DisplayName)).Scan(&id)
	if err != nil {
		return "", fmt.Errorf("bootstrap: create user: %w", err)
	}
	return id, nil
}

func displayNameOrNil(name string) *string {
	if name == "" {
		return nil
	}
	return &name
}

// upsertOrg creates the org or reuses by slug — never overwrites (§5.2).
func (r *Runner) upsertOrg(ctx context.Context, tx pgx.Tx, decl *Declaration) (string, error) {
	var id string
	err := tx.QueryRow(ctx, `SELECT id FROM orgs WHERE slug = $1`, decl.OrgSlug).Scan(&id)
	switch {
	case err == nil:
		return id, nil
	case !errors.Is(err, pgx.ErrNoRows):
		return "", fmt.Errorf("bootstrap: lookup org: %w", err)
	}
	err = tx.QueryRow(ctx,
		`INSERT INTO orgs (slug, name) VALUES ($1, $2)
		 ON CONFLICT (slug) DO UPDATE SET slug = EXCLUDED.slug RETURNING id`,
		decl.OrgSlug, decl.OrgName).Scan(&id)
	if err != nil {
		return "", fmt.Errorf("bootstrap: create org: %w", err)
	}
	return id, nil
}

func (r *Runner) ensureMembership(ctx context.Context, tx pgx.Tx, orgID, userID string) error {
	// Bootstrap user is always org_admin (§4 identity model). Existing
	// memberships are never downgraded — DO NOTHING on conflict.
	_, err := tx.Exec(ctx,
		`INSERT INTO org_members (org_id, user_id, role) VALUES ($1, $2, 'org_admin')
		 ON CONFLICT (org_id, user_id) DO NOTHING`, orgID, userID)
	if err != nil {
		return fmt.Errorf("bootstrap: ensure org membership: %w", err)
	}
	return nil
}

// upsertProject creates the project or reuses by (org, slug) — never
// overwrites (§5.2).
func (r *Runner) upsertProject(ctx context.Context, tx pgx.Tx, decl *Declaration, orgID string) (string, error) {
	var id string
	err := tx.QueryRow(ctx,
		`SELECT id FROM projects WHERE org_id = $1 AND slug = $2`, orgID, decl.ProjectSlug).Scan(&id)
	switch {
	case err == nil:
		return id, nil
	case !errors.Is(err, pgx.ErrNoRows):
		return "", fmt.Errorf("bootstrap: lookup project: %w", err)
	}
	err = tx.QueryRow(ctx,
		`INSERT INTO projects (org_id, slug, name) VALUES ($1, $2, $3)
		 ON CONFLICT (org_id, slug) DO UPDATE SET slug = EXCLUDED.slug RETURNING id`,
		orgID, decl.ProjectSlug, decl.ProjectName).Scan(&id)
	if err != nil {
		return "", fmt.Errorf("bootstrap: create project: %w", err)
	}
	return id, nil
}

// ensureAPIKey honors the §5.1 api_key contract: pre-chosen key from
// key_env (validated), else a generated sk_ key.
func (r *Runner) ensureAPIKey(ctx context.Context, tx pgx.Tx, decl *Declaration, orgID, userID string, getenv func(string) string) (*KeyResult, error) {
	token, generated, err := decl.ResolveAPIKey(getenv)
	if err != nil {
		return nil, err
	}
	if generated {
		t, hash, err := r.MintAPIKey()
		if err != nil {
			return nil, fmt.Errorf("bootstrap: mint api key: %w", err)
		}
		token = t
		return r.insertAPIKey(ctx, tx, decl, orgID, userID, token, hash, true)
	}
	if err := auth.ValidateAPIKeyFormat(token); err != nil {
		return nil, fmt.Errorf("bootstrap: %s does not hold a valid sk_ key: %w", decl.APIKey.KeyEnv, err)
	}
	hash := auth.APIKeyHash(token)
	return r.insertAPIKey(ctx, tx, decl, orgID, userID, token, hash, false)
}

func (r *Runner) insertAPIKey(ctx context.Context, tx pgx.Tx, decl *Declaration, orgID, userID, token string, hash []byte, generated bool) (*KeyResult, error) {
	name := decl.APIKey.Name
	if name == "" {
		name = "bootstrap-key"
	}
	prefix := auth.APIKeyPrefix(token)
	var id string
	err := tx.QueryRow(ctx,
		`INSERT INTO api_keys (org_id, project_id, user_id, name, prefix, key_hash)
		 VALUES ($1, NULL, $2, $3, $4, $5) RETURNING id`,
		orgID, userID, name, prefix, hash).Scan(&id)
	if err != nil {
		return nil, fmt.Errorf("bootstrap: create api key: %w", err)
	}
	return &KeyResult{ID: id, Name: name, Token: token, Generated: generated}, nil
}

func equalBytes(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// resultArtifact is the on-disk artifact shape (§5.2).
type resultArtifact struct {
	AppliedAt   string `json:"applied_at"`
	UserEmail   string `json:"user_email"`
	OrgSlug     string `json:"org_slug"`
	OrgID       string `json:"org_id"`
	ProjectSlug string `json:"project_slug"`
	ProjectID   string `json:"project_id"`
	APIKey      *struct {
		Name      string `json:"name"`
		Generated bool   `json:"generated"`
		Key       string `json:"key"`
	} `json:"api_key,omitempty"`
}

func writeArtifact(getenv func(string) string, decl *Declaration, res *Result) error {
	art := resultArtifact{
		AppliedAt:   time.Now().UTC().Format(time.RFC3339),
		UserEmail:   decl.UserEmail,
		OrgSlug:     decl.OrgSlug,
		OrgID:       res.OrgID,
		ProjectSlug: decl.ProjectSlug,
		ProjectID:   res.ProjectID,
	}
	if res.APIKey != nil {
		art.APIKey = &struct {
			Name      string `json:"name"`
			Generated bool   `json:"generated"`
			Key       string `json:"key"`
		}{Name: res.APIKey.Name, Generated: res.APIKey.Generated, Key: res.APIKey.Token}
	}
	body, err := json.MarshalIndent(art, "", "  ")
	if err != nil {
		return fmt.Errorf("bootstrap: marshal result artifact: %w", err)
	}
	return WriteResultArtifact(ResultPathFor(getenv), body)
}
