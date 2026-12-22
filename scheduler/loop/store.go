// Package loop implements the solti-scheduler tick loop (solti-oss spec
// §8): provision / supervise / teardown passes over agent_sessions,
// the 15-minute no-viewer idle kill, and the hourly orphan reaper.
//
// Replication semantics: session claiming is atomic (Postgres
// FOR UPDATE SKIP LOCKED, §8) and the optional Redis coordination
// layer (see internal/redisx.Coordination — locks `SET NX PX` +
// cooldowns `SET EX`) guards the non-idempotent transitions
// (provisioning kickoff, teardown) and prevents provision thrash per
// session and per VM size. Without Redis the loop behaves
// single-replica; with Redis, multiple scheduler replicas are safe —
// the DB CAS transitions remain the correctness authority and Redis
// failures degrade to fail-open.
package loop

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Session states (§7.1).
const (
	StateScheduled    = "scheduled"
	StateProvisioning = "provisioning"
	StateBooting      = "booting"
	StateRunning      = "running"
	StateIdle         = "idle"
	StateTurnRunning  = "turn_running"
	StateTearingDown  = "tearing_down"
	StateCompleted    = "completed"
	StateFailed       = "failed"
	StateCanceled     = "canceled"
)

// SessionRow is the scheduler's projection of agent_sessions.
type SessionRow struct {
	ID             string
	ProjectID      string
	State          string
	Template       json.RawMessage
	VM             json.RawMessage
	CostEstimate   json.RawMessage
	Error          *string
	DispatchedAt   *time.Time
	StartedAt      *time.Time
	FinishedAt     *time.Time
	IdleSince      *time.Time
	TimeoutSeconds int
	CreatedAt      time.Time
}

// VMRefJSON is the shape stored in agent_sessions.vm (§6.2): VMRef +
// size + spot + region/zone + PlacementDecision metadata.
type VMRefJSON struct {
	Provider   string `json:"provider"`
	ProviderID string `json:"provider_id"`
	// MetadataID is the §7.2 binding id (the metadata-server instance id
	// the VM self-reports); empty on single-identifier providers.
	MetadataID string          `json:"metadata_id,omitempty"`
	Zone       string          `json:"zone"`
	Region     string          `json:"region"`
	Size       json.RawMessage `json:"size,omitempty"`
	Spot       bool            `json:"spot"`
	Decision   json.RawMessage `json:"decision,omitempty"`
}

// Store is the scheduler's persistence seam (pgx implementation +
// in-memory test double).
type Store interface {
	// ClaimScheduled atomically moves up to limit scheduled sessions to
	// provisioning and returns them (SKIP LOCKED, §8).
	ClaimScheduled(ctx context.Context, limit int) ([]SessionRow, error)
	// ReleaseClaim returns a claimed-but-not-provisioned session (state
	// provisioning, no vm record) to the scheduled queue — used when the
	// §8 Redis cooldown/lock layer says another tick or replica should
	// take it. Returns false when the row moved on in the meantime.
	ReleaseClaim(ctx context.Context, id string) (bool, error)
	// ByState returns sessions in the given states (oldest first).
	ByState(ctx context.Context, states []string, limit int) ([]SessionRow, error)
	// Get loads one session.
	Get(ctx context.Context, id string) (SessionRow, error)
	// UpdateVM sets the vm jsonb.
	UpdateVM(ctx context.Context, id string, vm VMRefJSON) error
	// Transition moves a session from one of fromStates to to; returns
	// false when the row is no longer in a fromState.
	Transition(ctx context.Context, id string, from []string, to string, setErr string) (bool, error)
	// SetIdleSince overwrites idle_since (nil clears).
	SetIdleSince(ctx context.Context, id string, since *time.Time) error
	// SetCostEstimate stores the §11 estimate jsonb.
	SetCostEstimate(ctx context.Context, id string, estimate json.RawMessage) error
	// AppendEvent adds a session_events row (audit trail, §12).
	AppendEvent(ctx context.Context, id, kind string, payload any) error
	// SessionsByVMIDs maps provider VM ids to session rows (reaper).
	SessionsByVMIDs(ctx context.Context, providerIDs []string) (map[string]SessionRow, error)
}

// PGStore is the pgx-backed Store.
type PGStore struct{ pool *pgxpool.Pool }

// NewPGStore builds the production store.
func NewPGStore(pool *pgxpool.Pool) *PGStore { return &PGStore{pool: pool} }

// ClaimScheduled implements Store. Single statement: SELECT … FOR UPDATE
// SKIP LOCKED inside UPDATE … RETURNING keeps concurrent schedulers from
// double-claiming.
func (s *PGStore) ClaimScheduled(ctx context.Context, limit int) ([]SessionRow, error) {
	rows, err := s.pool.Query(ctx, `
		UPDATE agent_sessions
		SET state = 'provisioning', dispatched_at = now()
		WHERE id IN (
			SELECT id FROM agent_sessions
			WHERE state = 'scheduled'
			ORDER BY created_at, id
			LIMIT $1
			FOR UPDATE SKIP LOCKED
		)
		RETURNING id, project_id, state, template, vm, cost_estimate, error,
		          dispatched_at, started_at, finished_at, idle_since,
		          COALESCE((template->>'timeout_seconds')::int, 3600), created_at
	`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanRows(rows)
}

// ReleaseClaim implements Store: the claim is only reversible while the
// session is still provisioning with no vm record (a concurrent
// supervisor may have already failed or advanced it).
func (s *PGStore) ReleaseClaim(ctx context.Context, id string) (bool, error) {
	tag, err := s.pool.Exec(ctx, `
		UPDATE agent_sessions
		SET state = 'scheduled', dispatched_at = NULL
		WHERE id = $1 AND state = 'provisioning' AND vm IS NULL
	`, id)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

// ByState implements Store.
func (s *PGStore) ByState(ctx context.Context, states []string, limit int) ([]SessionRow, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, project_id, state, template, vm, cost_estimate, error,
		       dispatched_at, started_at, finished_at, idle_since,
		       COALESCE((template->>'timeout_seconds')::int, 3600), created_at
		FROM agent_sessions
		WHERE state = ANY($1)
		ORDER BY created_at, id
		LIMIT $2
	`, states, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanRows(rows)
}

func scanRows(rows pgx.Rows) ([]SessionRow, error) {
	out := []SessionRow{}
	for rows.Next() {
		var r SessionRow
		if err := rows.Scan(&r.ID, &r.ProjectID, &r.State, &r.Template, &r.VM, &r.CostEstimate, &r.Error,
			&r.DispatchedAt, &r.StartedAt, &r.FinishedAt, &r.IdleSince, &r.TimeoutSeconds, &r.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Get implements Store.
func (s *PGStore) Get(ctx context.Context, id string) (SessionRow, error) {
	var r SessionRow
	err := s.pool.QueryRow(ctx, `
		SELECT id, project_id, state, template, vm, cost_estimate, error,
		       dispatched_at, started_at, finished_at, idle_since,
		       COALESCE((template->>'timeout_seconds')::int, 3600), created_at
		FROM agent_sessions WHERE id = $1
	`, id).Scan(&r.ID, &r.ProjectID, &r.State, &r.Template, &r.VM, &r.CostEstimate, &r.Error,
		&r.DispatchedAt, &r.StartedAt, &r.FinishedAt, &r.IdleSince, &r.TimeoutSeconds, &r.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return SessionRow{}, ErrNotFound
	}
	return r, err
}

// ErrNotFound marks a missing session row.
var ErrNotFound = errors.New("loop: session not found")

// UpdateVM implements Store.
func (s *PGStore) UpdateVM(ctx context.Context, id string, vm VMRefJSON) error {
	raw, err := json.Marshal(vm)
	if err != nil {
		return err
	}
	_, err = s.pool.Exec(ctx, `UPDATE agent_sessions SET vm = $2 WHERE id = $1`, id, raw)
	return err
}

// Transition implements Store.
func (s *PGStore) Transition(ctx context.Context, id string, from []string, to string, setErr string) (bool, error) {
	tag, err := s.pool.Exec(ctx, `
		UPDATE agent_sessions
		SET state = $2,
		    error = NULLIF($3, ''),
		    finished_at = CASE WHEN $2 IN ('completed','failed','canceled') THEN now() ELSE finished_at END
		WHERE id = $1 AND state = ANY($4)
	`, id, to, setErr, from)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

// SetIdleSince implements Store.
func (s *PGStore) SetIdleSince(ctx context.Context, id string, since *time.Time) error {
	_, err := s.pool.Exec(ctx, `UPDATE agent_sessions SET idle_since = $2 WHERE id = $1`, id, since)
	return err
}

// SetCostEstimate implements Store.
func (s *PGStore) SetCostEstimate(ctx context.Context, id string, estimate json.RawMessage) error {
	_, err := s.pool.Exec(ctx, `UPDATE agent_sessions SET cost_estimate = $2 WHERE id = $1`, id, estimate)
	return err
}

// AppendEvent implements Store.
func (s *PGStore) AppendEvent(ctx context.Context, id, kind string, payload any) error {
	var raw []byte
	if payload != nil {
		raw, _ = json.Marshal(payload)
	}
	_, err := s.pool.Exec(ctx, `INSERT INTO session_events (session_id, kind, payload) VALUES ($1, $2, $3)`, id, kind, raw)
	return err
}

// SessionsByVMIDs implements Store.
func (s *PGStore) SessionsByVMIDs(ctx context.Context, providerIDs []string) (map[string]SessionRow, error) {
	out := map[string]SessionRow{}
	if len(providerIDs) == 0 {
		return out, nil
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id, project_id, state, template, vm, cost_estimate, error,
		       dispatched_at, started_at, finished_at, idle_since,
		       COALESCE((template->>'timeout_seconds')::int, 3600), created_at
		FROM agent_sessions
		WHERE vm->>'provider_id' = ANY($1)
	`, providerIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var r SessionRow
		if err := rows.Scan(&r.ID, &r.ProjectID, &r.State, &r.Template, &r.VM, &r.CostEstimate, &r.Error,
			&r.DispatchedAt, &r.StartedAt, &r.FinishedAt, &r.IdleSince, &r.TimeoutSeconds, &r.CreatedAt); err != nil {
			return nil, err
		}
		var vm VMRefJSON
		_ = json.Unmarshal(r.VM, &vm)
		out[vm.ProviderID] = r
	}
	return out, rows.Err()
}

// terminal returns true for §7.1 terminal states.
func terminal(state string) bool {
	switch state {
	case StateCompleted, StateFailed, StateCanceled:
		return true
	}
	return false
}

// shortSessionName builds the provider VM name for a session: the
// provider id doubles as the provisioning record for §7.2 token binding.
func shortSessionName(sessionID string) string {
	const max = 63 // GCP/AWS/Azure name limit
	name := "solti-s-" + sessionID
	if len(name) > max {
		name = name[:max]
	}
	name = sanitizeVMName(name)
	return name
}

// sanitizeVMName lowercases and strips characters providers reject.
func sanitizeVMName(name string) string {
	out := make([]rune, 0, len(name))
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-':
			out = append(out, r)
		case r >= 'A' && r <= 'Z':
			out = append(out, r+'a'-'A')
		default:
			out = append(out, '-')
		}
	}
	return string(out)
}
