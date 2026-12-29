package server

// Project secret registry endpoints (solti-oss spec §7.6, W13) under
// /v1, guarded by requireAuth (JWT user or sk_ key, §4). The registry
// stores ${secrets.NAME} values SEALED at rest (secretsbox, §12); NO
// endpoint ever returns a value — list/read expose name + description +
// timestamps only. Session templates reference entries at creation and
// the broker injects resolved values at dispatch (§7.6).

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/solti-oss/solti/internal/broker"
)

// secretJSON is the list/read shape — never a value.
type secretJSON struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	Description string    `json:"description,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// handleListSecrets implements GET .../secrets (values never returned).
func (s *Server) handleListSecrets(w http.ResponseWriter, r *http.Request) {
	id, ok := identityFrom(r.Context())
	if !ok {
		writeJSON(w, http.StatusUnauthorized, errJSON("authentication required"))
		return
	}
	_, projectID, status, err := s.resolveProjectScope(r.Context(), id, r.PathValue("orgID"), r.PathValue("projectID"))
	if err != nil {
		writeJSON(w, status, errJSON(err.Error()))
		return
	}
	rows, err := s.pool.Query(r.Context(), `
		SELECT id, name, COALESCE(description, ''), created_at, updated_at
		FROM project_secrets WHERE project_id = $1
		ORDER BY name LIMIT 500
	`, projectID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errJSON("secret list failed"))
		return
	}
	defer rows.Close()
	out := []secretJSON{}
	for rows.Next() {
		var sec secretJSON
		if err := rows.Scan(&sec.ID, &sec.Name, &sec.Description, &sec.CreatedAt, &sec.UpdatedAt); err != nil {
			writeJSON(w, http.StatusInternalServerError, errJSON("secret scan failed"))
			return
		}
		out = append(out, sec)
	}
	writeJSON(w, http.StatusOK, out)
}

// handleCreateSecret implements POST .../secrets {name, value,
// description}. The value is sealed immediately (§12) and never echoed.
func (s *Server) handleCreateSecret(w http.ResponseWriter, r *http.Request) {
	id, ok := identityFrom(r.Context())
	if !ok {
		writeJSON(w, http.StatusUnauthorized, errJSON("authentication required"))
		return
	}
	_, projectID, status, err := s.resolveProjectScope(r.Context(), id, r.PathValue("orgID"), r.PathValue("projectID"))
	if err != nil {
		writeJSON(w, status, errJSON(err.Error()))
		return
	}
	if s.Sealer == nil {
		writeJSON(w, http.StatusServiceUnavailable, errJSON("secret sealing unavailable (SOLTI_SECRETS_KEY unset)"))
		return
	}
	var req struct {
		Name        string `json:"name"`
		Value       string `json:"value"`
		Description string `json:"description"`
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil || json.Unmarshal(body, &req) != nil {
		writeJSON(w, http.StatusBadRequest, errJSON("invalid json body"))
		return
	}
	if !broker.ValidRegistryName(req.Name) {
		writeJSON(w, http.StatusBadRequest, errJSON("secret name must match [a-z0-9_]+ (max 128 chars)"))
		return
	}
	if req.Value == "" {
		writeJSON(w, http.StatusBadRequest, errJSON("secret value is required"))
		return
	}
	sealed, err := s.Sealer.Seal([]byte(req.Value))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errJSON("secret sealing failed"))
		return
	}
	var sec secretJSON
	err = s.pool.QueryRow(r.Context(), `
		INSERT INTO project_secrets (project_id, name, sealed_value, description)
		VALUES ($1, $2, $3, NULLIF($4, ''))
		RETURNING id, name, COALESCE(description, ''), created_at, updated_at
	`, projectID, req.Name, []byte(sealed), req.Description).
		Scan(&sec.ID, &sec.Name, &sec.Description, &sec.CreatedAt, &sec.UpdatedAt)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		writeJSON(w, http.StatusConflict, errJSON("a secret with this name already exists in the project"))
		return
	}
	if err != nil {
		slog.ErrorContext(r.Context(), "secret create failed", "err", err)
		writeJSON(w, http.StatusInternalServerError, errJSON("secret create failed"))
		return
	}
	writeJSON(w, http.StatusCreated, sec)
}

// handleGetSecret implements GET .../secrets/{secretName} (metadata
// only — values are never returned by any endpoint).
func (s *Server) handleGetSecret(w http.ResponseWriter, r *http.Request) {
	id, ok := identityFrom(r.Context())
	if !ok {
		writeJSON(w, http.StatusUnauthorized, errJSON("authentication required"))
		return
	}
	_, projectID, status, err := s.resolveProjectScope(r.Context(), id, r.PathValue("orgID"), r.PathValue("projectID"))
	if err != nil {
		writeJSON(w, status, errJSON(err.Error()))
		return
	}
	var sec secretJSON
	err = s.pool.QueryRow(r.Context(), `
		SELECT id, name, COALESCE(description, ''), created_at, updated_at
		FROM project_secrets WHERE project_id = $1 AND name = $2
	`, projectID, r.PathValue("secretName")).
		Scan(&sec.ID, &sec.Name, &sec.Description, &sec.CreatedAt, &sec.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		writeJSON(w, http.StatusNotFound, errJSON("secret not found"))
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errJSON("secret read failed"))
		return
	}
	writeJSON(w, http.StatusOK, sec)
}

// handleUpdateSecret implements PATCH .../secrets/{secretName}
// {value?, description?}: re-seals on a new value, bumps updated_at
// (sessions referencing it pick up the new version at their next
// dispatch — credential_refs records the injected version).
func (s *Server) handleUpdateSecret(w http.ResponseWriter, r *http.Request) {
	id, ok := identityFrom(r.Context())
	if !ok {
		writeJSON(w, http.StatusUnauthorized, errJSON("authentication required"))
		return
	}
	_, projectID, status, err := s.resolveProjectScope(r.Context(), id, r.PathValue("orgID"), r.PathValue("projectID"))
	if err != nil {
		writeJSON(w, status, errJSON(err.Error()))
		return
	}
	if s.Sealer == nil {
		writeJSON(w, http.StatusServiceUnavailable, errJSON("secret sealing unavailable (SOLTI_SECRETS_KEY unset)"))
		return
	}
	var req struct {
		Value       *string `json:"value"`
		Description *string `json:"description"`
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil || json.Unmarshal(body, &req) != nil {
		writeJSON(w, http.StatusBadRequest, errJSON("invalid json body"))
		return
	}
	if req.Value == nil && req.Description == nil {
		writeJSON(w, http.StatusBadRequest, errJSON("nothing to update (value or description required)"))
		return
	}
	if req.Value != nil && *req.Value == "" {
		writeJSON(w, http.StatusBadRequest, errJSON("secret value must be non-empty"))
		return
	}
	sealedValue := []byte(nil)
	if req.Value != nil {
		box, err := s.Sealer.Seal([]byte(*req.Value))
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, errJSON("secret sealing failed"))
			return
		}
		sealedValue = []byte(box)
	}
	var sec secretJSON
	err = s.pool.QueryRow(r.Context(), `
		UPDATE project_secrets SET
			sealed_value = COALESCE($3, sealed_value),
			description = COALESCE($4, description),
			updated_at = now()
		WHERE project_id = $1 AND name = $2
		RETURNING id, name, COALESCE(description, ''), created_at, updated_at
	`, projectID, r.PathValue("secretName"), sealedValue, req.Description).
		Scan(&sec.ID, &sec.Name, &sec.Description, &sec.CreatedAt, &sec.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		writeJSON(w, http.StatusNotFound, errJSON("secret not found"))
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errJSON("secret update failed"))
		return
	}
	writeJSON(w, http.StatusOK, sec)
}

// handleDeleteSecret implements DELETE .../secrets/{secretName}.
func (s *Server) handleDeleteSecret(w http.ResponseWriter, r *http.Request) {
	id, ok := identityFrom(r.Context())
	if !ok {
		writeJSON(w, http.StatusUnauthorized, errJSON("authentication required"))
		return
	}
	_, projectID, status, err := s.resolveProjectScope(r.Context(), id, r.PathValue("orgID"), r.PathValue("projectID"))
	if err != nil {
		writeJSON(w, status, errJSON(err.Error()))
		return
	}
	tag, err := s.pool.Exec(r.Context(), `
		DELETE FROM project_secrets WHERE project_id = $1 AND name = $2
	`, projectID, r.PathValue("secretName"))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errJSON("secret delete failed"))
		return
	}
	if tag.RowsAffected() == 0 {
		writeJSON(w, http.StatusNotFound, errJSON("secret not found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"name": r.PathValue("secretName"), "deleted": "true"})
}

// validateSecretRefs applies the §7.6 create-time rule: every
// ${secrets.NAME} referenced in env values must exist in the project
// registry (404-style error naming the missing reference), and every
// external-store reference must point at a store this deployment
// resolves (400 otherwise). External-store existence is NOT probed at
// create time (stores are fetched at dispatch only); the names are
// validated for grammar by the parser.
func (s *Server) validateSecretRefs(ctx contextT, projectID string, env map[string]string) (int, string) {
	// Create-time lint: a token that looks like a reference but does not
	// parse (unknown store namespace, malformed registry name) fails
	// closed instead of silently embedding an unresolvable value.
	if bad := broker.MalformedRefs(env); len(bad) > 0 {
		return http.StatusBadRequest, "invalid secret reference: " + bad[0]
	}
	for _, ref := range broker.References(env) {
		switch ref.Store {
		case broker.StoreRegistry:
			var exists bool
			if err := s.pool.QueryRow(ctx, `
				SELECT EXISTS (SELECT 1 FROM project_secrets WHERE project_id = $1 AND name = $2)
			`, projectID, ref.Name).Scan(&exists); err != nil {
				return http.StatusInternalServerError, "secret reference check failed"
			}
			if !exists {
				return http.StatusNotFound, "referenced secret not found: " + ref.String()
			}
		default:
			if s.Broker == nil || s.Broker.Sources[ref.Store] == nil {
				return http.StatusBadRequest, "unknown secret store in reference: " + ref.String()
			}
		}
	}
	return 0, ""
}
