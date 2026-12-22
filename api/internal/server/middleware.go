package server

// requireAuth (spec §4, §9.3): `Authorization: Bearer` carrying either a
// JWT access token (dashboard/SDK user) or an sk_ API key (§4:
// `Authorization: Bearer sk_...` on /v1/*). The sk_ path resolves the
// key by stored prefix, verifies the SHA-256 digest in constant time,
// rejects revoked keys, and touches last_used_at.

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/solti-oss/solti/api/internal/auth"
)

// Identity is the resolved caller.
type Identity struct {
	UserID   string // JWT path
	APIKeyID string // sk_ path
	Email    string
	// OrgID is the key's org scope (sk_ path). JWT callers resolve org
	// access per resource via org_members.
	OrgID string
	// ProjectID is the key's project scope; empty = org-scoped key (§4).
	ProjectID string
	// Role is the caller's org role for JWT callers ("org_admin"/"member").
	Role string
}

// IsAPIKey reports whether the caller authenticated with an sk_ key.
func (id Identity) IsAPIKey() bool { return id.APIKeyID != "" }

type identityKey struct{}

// identityFrom returns the resolved Identity (ok=false when absent).
func identityFrom(ctx context.Context) (Identity, bool) {
	id, ok := ctx.Value(identityKey{}).(Identity)
	return id, ok
}

// requireAuth wraps a handler with JWT-or-sk_ authentication.
func (s *Server) requireAuth(next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw := bearerToken(r)
		if raw == "" {
			writeJSON(w, http.StatusUnauthorized, errJSON("authentication required"))
			return
		}
		if strings.HasPrefix(raw, "sk_") {
			id, ok := s.authenticateAPIKey(r.Context(), raw)
			if !ok {
				writeJSON(w, http.StatusUnauthorized, errJSON("invalid api key"))
				return
			}
			next.ServeHTTP(w, r.WithContext(withIdentity(r, id)))
			return
		}
		user, err := s.tokens.VerifyAccess(raw)
		if err != nil {
			writeJSON(w, http.StatusUnauthorized, errJSON("invalid token"))
			return
		}
		id := Identity{UserID: user}
		next.ServeHTTP(w, r.WithContext(withIdentity(r, id)))
	})
}

// bearerToken extracts the Authorization: Bearer value.
func bearerToken(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if h == "" {
		return ""
	}
	parts := strings.SplitN(h, " ", 2)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
		return ""
	}
	return strings.TrimSpace(parts[1])
}

// authenticateAPIKey implements the §4 sk_ verification chain: prefix
// lookup → SHA-256 verify (constant time) → revocation → last_used_at
// touch. Multiple keys may share a display prefix (11 chars); every
// non-revoked candidate is checked.
func (s *Server) authenticateAPIKey(ctx context.Context, token string) (Identity, bool) {
	if err := auth.ValidateAPIKeyFormat(token); err != nil {
		return Identity{}, false
	}
	prefix := auth.APIKeyPrefix(token)
	rows, err := s.pool.Query(ctx, `
		SELECT id, org_id, project_id, key_hash
		FROM api_keys
		WHERE prefix = $1 AND revoked_at IS NULL
	`, prefix)
	if err != nil {
		return Identity{}, false
	}
	defer rows.Close()
	type candidate struct {
		id, orgID string
		projectID *string
		keyHash   []byte
	}
	var candidates []candidate
	for rows.Next() {
		var c candidate
		if err := rows.Scan(&c.id, &c.orgID, &c.projectID, &c.keyHash); err != nil {
			return Identity{}, false
		}
		candidates = append(candidates, c)
	}
	if err := rows.Err(); err != nil {
		return Identity{}, false
	}
	for _, c := range candidates {
		if !auth.VerifyAPIKeyHash(token, c.keyHash) {
			continue
		}
		// §4: keys track usage; touch last_used_at (best-effort).
		_, _ = s.pool.Exec(ctx, `UPDATE api_keys SET last_used_at = $2 WHERE id = $1`, c.id, time.Now())
		id := Identity{APIKeyID: c.id, OrgID: c.orgID}
		if c.projectID != nil {
			id.ProjectID = *c.projectID
		}
		return id, true
	}
	return Identity{}, false
}
