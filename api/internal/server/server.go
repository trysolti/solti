// Package server wires the solti-api HTTP surface: auth endpoints (§4),
// the /v1/me/summary payload driving the dashboard redirect rule (§5.3),
// and health endpoints (§12).
package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/solti-oss/solti/api/internal/auth"
	"github.com/solti-oss/solti/internal/broker"
	"github.com/solti-oss/solti/internal/cost"
	"github.com/solti-oss/solti/internal/metrics"
	"github.com/solti-oss/solti/internal/provider/registry"
	"github.com/solti-oss/solti/internal/provider/storage"
	"github.com/solti-oss/solti/internal/secretsbox"
	"github.com/solti-oss/solti/internal/vmtoken"
)

// Server is the solti-api HTTP surface: auth (§4), the /v1 resource
// surface (§7.1, §9.3) and the §7.2/§7.3 VM paths.
type Server struct {
	pool          *pgxpool.Pool
	tokens        *auth.TokenIssuer
	CLI           auth.CLIAuthStore
	LoginThrottle LoginThrottle

	// VM token store (§7.2); defaults to the Postgres backend over pool.
	VM *vmtoken.Store
	// Sealer seals session env values at rest (§12, SOLTI_SECRETS_KEY).
	// Session creation fails closed when nil.
	Sealer *secretsbox.Sealer
	// signingSecret is the shared §4 JWT secret used to verify the
	// gateway's §9.1 tunnel auto-dispatch lookups (HMAC over the raw
	// body, X-Solti-Gateway-Signature). nil = dispatch lookups rejected.
	signingSecret []byte
	// Registry/Storage are optional external providers (§3.3/§3.4);
	// builtin equivalents land with W4 packaging. When nil, the §7.2
	// bundle omits the corresponding parts.
	Registry registry.RegistryProvider
	Storage  storage.StorageProvider
	// GatewayWSURL is the optional public WSS URL in the bundle (§7.2).
	GatewayWSURL string
	// registryProxy is the optional builtin-registry /v2/ pull proxy
	// (§3.4, WithRegistryProxy).
	registryProxy *RegistryProxy
	// Broker is the §7.6 credential broker (W13): resolves ${...}
	// secret references and mints per-run host-IAM credentials at
	// dispatch (bootstrap-bundle assembly). nil = bundles carry the
	// stored template unchanged (tests / not-yet-wired deployments).
	Broker *broker.Broker
	// Cost is the §11 estimator behind the §9.3 spend endpoint; it must
	// use the same price tables as the scheduler so the endpoint reports
	// the monthly-cap check's own numbers. Defaults to the bundled
	// tables; main overrides via WithCost.
	Cost *cost.Estimator
	// Metrics instruments the §12 surface.
	Metrics *metrics.Set
}

// Option configures optional server capabilities.
type Option func(*Server)

// WithSealer sets the session-env sealer (§12).
func WithSealer(s *secretsbox.Sealer) Option { return func(sv *Server) { sv.Sealer = s } }

// WithSigningSecret sets the shared §4 secret used to verify the
// gateway's §9.1 tunnel-dispatch lookups (HMAC, X-Solti-Gateway-Signature).
func WithSigningSecret(secret []byte) Option { return func(sv *Server) { sv.signingSecret = secret } }

// WithRegistry sets the external RegistryProvider for the §7.2 bundle.
func WithRegistry(r registry.RegistryProvider) Option { return func(sv *Server) { sv.Registry = r } }

// WithStorage sets the external StorageProvider for the §7.2 bundle.
func WithStorage(st storage.StorageProvider) Option { return func(sv *Server) { sv.Storage = st } }

// WithGatewayWSURL sets the public WSS URL carried in the §7.2 bundle.
func WithGatewayWSURL(u string) Option { return func(sv *Server) { sv.GatewayWSURL = u } }

// WithMetrics injects the metric set (shared with main).
func WithMetrics(m *metrics.Set) Option { return func(sv *Server) { sv.Metrics = m } }

// WithLoginThrottle overrides the §4 login limiter (the default is the
// in-process fixed window; main installs the Redis token bucket when
// SOLTI_REDIS_ADDR is configured).
func WithLoginThrottle(t LoginThrottle) Option { return func(sv *Server) { sv.LoginThrottle = t } }

// WithRegistryProxy mounts the builtin-registry /v2/ pull proxy (§3.4:
// blob pulls proxied over the API's own domain; the proxy enforces the
// generated pull credentials before forwarding).
func WithRegistryProxy(rp *RegistryProxy) Option { return func(sv *Server) { sv.registryProxy = rp } }

// WithBroker sets the §7.6 credential broker (W13): dispatch-time
// reference resolution + per-run host-IAM minting.
func WithBroker(b *broker.Broker) Option { return func(sv *Server) { sv.Broker = b } }

// WithCost sets the §11 estimator for the §9.3 spend endpoint (same
// price-table sources as the scheduler: cost.price_table +
// cost.model_price_table).
func WithCost(e *cost.Estimator) Option { return func(sv *Server) { sv.Cost = e } }

// New builds the HTTP server with the default login throttle (§4:
// rate-limited; the in-process fixed window is the W2 default until the
// Redis token bucket lands in W4) and the DB-backed VM token store (§7.2).
func New(pool *pgxpool.Pool, tokens *auth.TokenIssuer, cli auth.CLIAuthStore, opts ...Option) *Server {
	s := &Server{
		pool:          pool,
		tokens:        tokens,
		CLI:           cli,
		LoginThrottle: NewFixedWindowThrottle(10, time.Minute),
		VM:            vmtoken.NewStore(vmtoken.NewPGBackend(pool)),
		Cost:          cost.NewEstimator("bundled"),
		Metrics:       metrics.New(),
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// statusWriter captures the response status for request metrics.
type statusWriter struct {
	http.ResponseWriter
	status int
}

func (sw *statusWriter) WriteHeader(code int) {
	sw.status = code
	sw.ResponseWriter.WriteHeader(code)
}

// Handler returns the routed http.Handler, instrumented with §12
// request counters.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := contextWithTimeout(r, 2*time.Second)
		defer cancel()
		if err := s.pool.Ping(ctx); err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "db unavailable"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
	})
	mux.Handle("GET /metrics", s.Metrics.Handler())
	// §3.4 builtin pull proxy (nil = no builtin registry configured).
	if s.registryProxy != nil {
		mux.Handle("/v2/", s.registryProxy.Handler())
	}

	mux.HandleFunc("POST /v1/auth/login", s.handleLogin)
	mux.HandleFunc("POST /v1/auth/refresh", s.handleRefresh)

	// CLI PKCE flow (§4).
	mux.HandleFunc("GET /auth/cli/start", s.handleCLIStart)
	mux.HandleFunc("POST /v1/auth/cli/approve", s.handleCLIApprove)
	mux.HandleFunc("POST /auth/cli/token", s.handleCLIToken)

	// Authenticated /v1 surface.
	mux.Handle("GET /v1/me/summary", s.requireUser(http.HandlerFunc(s.handleMeSummary)))

	// Agent-session resources (§7.1); JWT user or sk_ key auth (§4).
	mux.Handle("POST /v1/orgs/{orgID}/projects/{projectID}/agent-sessions", s.requireAuth(s.handleCreateAgentSession))
	mux.Handle("GET /v1/orgs/{orgID}/projects/{projectID}/agent-sessions", s.requireAuth(s.handleListAgentSessions))
	mux.Handle("GET /v1/orgs/{orgID}/projects/{projectID}/agent-sessions/{sessionID}", s.requireAuth(s.handleGetAgentSession))
	mux.Handle("GET /v1/orgs/{orgID}/projects/{projectID}/agent-sessions/{sessionID}/events", s.requireAuth(s.handleSessionEvents))
	mux.Handle("POST /v1/orgs/{orgID}/projects/{projectID}/agent-sessions/{sessionID}/cancel", s.requireAuth(s.handleCancelAgentSession))

	// Project secret registry (§7.6, W13); same auth surface. Values
	// are sealed at rest (§12) and NEVER returned by any endpoint.
	mux.Handle("GET /v1/orgs/{orgID}/projects/{projectID}/secrets", s.requireAuth(s.handleListSecrets))
	mux.Handle("POST /v1/orgs/{orgID}/projects/{projectID}/secrets", s.requireAuth(s.handleCreateSecret))
	mux.Handle("GET /v1/orgs/{orgID}/projects/{projectID}/secrets/{secretName}", s.requireAuth(s.handleGetSecret))
	mux.Handle("PATCH /v1/orgs/{orgID}/projects/{projectID}/secrets/{secretName}", s.requireAuth(s.handleUpdateSecret))
	mux.Handle("DELETE /v1/orgs/{orgID}/projects/{projectID}/secrets/{secretName}", s.requireAuth(s.handleDeleteSecret))

	// Cron agent-session resources (§9.3); same auth surface.
	mux.Handle("POST /v1/orgs/{orgID}/projects/{projectID}/cron-agent-sessions", s.requireAuth(s.handleCreateCronSession))
	mux.Handle("GET /v1/orgs/{orgID}/projects/{projectID}/cron-agent-sessions", s.requireAuth(s.handleListCronSessions))
	mux.Handle("GET /v1/orgs/{orgID}/projects/{projectID}/cron-agent-sessions/{cronID}", s.requireAuth(s.handleGetCronSession))
	mux.Handle("PATCH /v1/orgs/{orgID}/projects/{projectID}/cron-agent-sessions/{cronID}", s.requireAuth(s.handlePatchCronSession))
	mux.Handle("DELETE /v1/orgs/{orgID}/projects/{projectID}/cron-agent-sessions/{cronID}", s.requireAuth(s.handleDeleteCronSession))
	mux.Handle("POST /v1/orgs/{orgID}/projects/{projectID}/cron-agent-sessions/{cronID}/trigger", s.requireAuth(s.handleTriggerCronSession))
	mux.Handle("GET /v1/orgs/{orgID}/projects/{projectID}/cron-agent-sessions/{cronID}/runs", s.requireAuth(s.handleListCronRuns))
	mux.Handle("GET /v1/orgs/{orgID}/projects/{projectID}/cron-agent-sessions/{cronID}/runs/{runID}", s.requireAuth(s.handleGetCronRun))
	mux.Handle("GET /v1/orgs/{orgID}/projects/{projectID}/cron-agent-sessions/{cronID}/runs/{runID}/transcript", s.requireAuth(s.handleCronRunTranscript))
	// §9.3/§9.4 month-to-date spend aggregate (shared §9.4 math).
	mux.Handle("GET /v1/orgs/{orgID}/projects/{projectID}/cron-agent-sessions/{cronID}/spend", s.requireAuth(s.handleGetCronSessionSpend))

	// §9.1 prompt auto-dispatch lookup (the session-gateway calls this
	// when a worker attaches to a tunnel; HMAC-signed, not sk_/JWT).
	mux.HandleFunc("POST /internal/tunnel/dispatch", s.handleTunnelDispatch)

	// §7.2/§7.3 VM paths (vm-token / callback-token auth, not sk_/JWT).
	mux.HandleFunc("POST /internal/vm/bootstrap", s.handleVMBootstrap)
	mux.HandleFunc("POST /internal/vm/start", s.handleVMStart)
	mux.HandleFunc("POST /internal/vm/heartbeat", s.handleVMHeartbeat)
	mux.HandleFunc("POST /internal/vm/finish", s.handleVMFinish)
	mux.HandleFunc("POST /internal/vm/logs", s.handleVMLogs)
	mux.HandleFunc("POST /internal/vm/metrics", s.handleVMMetrics)
	// W11 §7.5 artifact presign channel (callback-token auth).
	mux.HandleFunc("POST /internal/vm/artifact", s.handleVMArtifact)

	// §12 request counters around the whole mux (route pattern from the
	// matched ServeMux pattern).
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		mux.ServeHTTP(sw, r)
		route := r.Pattern
		if route == "" {
			route = "unmatched"
		}
		s.Metrics.HTTPRequests.WithLabelValues(r.Method, route, strconv.Itoa(sw.status)).Inc()
	})
}

// handleLogin verifies email/password (argon2id) and issues the token pair.
func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Email    string `json:"email"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, errJSON("invalid json body"))
		return
	}
	if req.Email == "" || req.Password == "" {
		writeJSON(w, http.StatusBadRequest, errJSON("email and password are required"))
		return
	}
	if !s.LoginThrottle.Allow(req.Email) {
		writeJSON(w, http.StatusTooManyRequests, errJSON("too many login attempts"))
		return
	}
	userID, hash, err := s.lookupPasswordHash(r.Context(), req.Email)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			// Same response for unknown email and wrong password (no
			// account enumeration); burn a hash compare for timing parity.
			s.LoginThrottle.Fail(req.Email)
			auth.VerifyPassword(dummyHash, req.Password)
			writeJSON(w, http.StatusUnauthorized, errJSON("invalid credentials"))
			return
		}
		writeJSON(w, http.StatusInternalServerError, errJSON("login failed"))
		return
	}
	if hash == "" || !auth.VerifyPassword(hash, req.Password) {
		s.LoginThrottle.Fail(req.Email)
		writeJSON(w, http.StatusUnauthorized, errJSON("invalid credentials"))
		return
	}
	s.issueTokenPair(w, r, userID)
}

// dummyHash is a valid PHC string burned on unknown-email logins for
// response-timing parity (no user enumeration).
var dummyHash = "$argon2id$v=19$m=2048,t=1,p=1$MDBhd2Vzb21lLXNhbHQtdmFsdWUxMjM0NXRlc3Q$c2VjcmV0a2V5dmFsdWVmb3JkdW1teWhhc2hvbmx5MzJieXRlczEyMzQ1"

func (s *Server) lookupPasswordHash(ctx contextT, email string) (string, string, error) {
	var id, hash string
	err := s.pool.QueryRow(ctx, `SELECT id, password_hash FROM users WHERE email = $1`, email).Scan(&id, &hash)
	return id, hash, err
}

func (s *Server) issueTokenPair(w http.ResponseWriter, r *http.Request, userID string) {
	access, err := s.tokens.IssueAccess(userID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errJSON("token issuance failed"))
		return
	}
	refresh, err := s.tokens.IssueRefresh(userID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errJSON("token issuance failed"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token":  access.Token,
		"refresh_token": refresh.Token,
		"expires_at":    access.Expires.UTC().Format(time.RFC3339),
		"token_type":    "Bearer",
	})
}

// handleRefresh exchanges a refresh token for a fresh pair.
func (s *Server) handleRefresh(w http.ResponseWriter, r *http.Request) {
	var req struct {
		RefreshToken string `json:"refresh_token"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, errJSON("invalid json body"))
		return
	}
	userID, err := s.tokens.VerifyRefresh(req.RefreshToken)
	if err != nil {
		writeJSON(w, http.StatusUnauthorized, errJSON("invalid refresh token"))
		return
	}
	s.issueTokenPair(w, r, userID)
}

// SummaryUser / SummaryOrg / SummaryProject form the GET /v1/me/summary
// payload (§5.3): the dashboard evaluates the 1-org/1-project rule on it.
type SummaryUser struct {
	ID          string `json:"id"`
	Email       string `json:"email"`
	DisplayName string `json:"display_name"`
}

type SummaryProject struct {
	ID   string `json:"id"`
	Slug string `json:"slug"`
	Name string `json:"name"`
}

type SummaryOrg struct {
	ID       string           `json:"id"`
	Slug     string           `json:"slug"`
	Name     string           `json:"name"`
	Role     string           `json:"role"`
	Projects []SummaryProject `json:"projects"`
}

type Summary struct {
	User SummaryUser  `json:"user"`
	Orgs []SummaryOrg `json:"orgs"`
}

func (s *Server) handleMeSummary(w http.ResponseWriter, r *http.Request) {
	userID := r.Context().Value(ctxUserID).(string)
	var email, display *string
	if err := s.pool.QueryRow(r.Context(),
		`SELECT email, display_name FROM users WHERE id = $1`, userID).Scan(&email, &display); err != nil {
		writeJSON(w, http.StatusUnauthorized, errJSON("unknown user"))
		return
	}
	summary := Summary{User: SummaryUser{ID: userID}}
	if email != nil {
		summary.User.Email = *email
	}
	if display != nil {
		summary.User.DisplayName = *display
	}
	rows, err := s.pool.Query(r.Context(), `
		SELECT o.id, o.slug, o.name, m.role
		FROM orgs o
		JOIN org_members m ON m.org_id = o.id
		WHERE m.user_id = $1
		ORDER BY o.created_at, o.id`, userID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errJSON("summary query failed"))
		return
	}
	defer rows.Close()
	orgIndex := map[string]int{}
	for rows.Next() {
		var org SummaryOrg
		if err := rows.Scan(&org.ID, &org.Slug, &org.Name, &org.Role); err != nil {
			writeJSON(w, http.StatusInternalServerError, errJSON("summary scan failed"))
			return
		}
		org.Projects = []SummaryProject{}
		orgIndex[org.ID] = len(summary.Orgs)
		summary.Orgs = append(summary.Orgs, org)
	}
	rows.Close()
	projRows, err := s.pool.Query(r.Context(), `
		SELECT p.org_id, p.id, p.slug, p.name
		FROM projects p
		JOIN org_members m ON m.org_id = p.org_id
		WHERE m.user_id = $1
		ORDER BY p.created_at, p.id`, userID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errJSON("summary query failed"))
		return
	}
	defer projRows.Close()
	for projRows.Next() {
		var orgID string
		var proj SummaryProject
		if err := projRows.Scan(&orgID, &proj.ID, &proj.Slug, &proj.Name); err != nil {
			writeJSON(w, http.StatusInternalServerError, errJSON("summary scan failed"))
			return
		}
		if idx, ok := orgIndex[orgID]; ok {
			summary.Orgs[idx].Projects = append(summary.Orgs[idx].Projects, proj)
		}
	}
	writeJSON(w, http.StatusOK, summary)
}

// --- CLI PKCE handlers (§4) ---

func (s *Server) handleCLIStart(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	challenge := q.Get("code_challenge")
	state := q.Get("state")
	redirect := q.Get("redirect_uri")
	if challenge == "" || state == "" || redirect == "" {
		writeJSON(w, http.StatusBadRequest, errJSON("code_challenge, state and redirect_uri are required"))
		return
	}
	if !isLoopbackOrDeepLink(redirect) {
		writeJSON(w, http.StatusBadRequest, errJSON("redirect_uri must be a loopback URL or solti:// deep link"))
		return
	}
	start := auth.CLIStart{
		State:         state,
		CodeChallenge: challenge,
		RedirectURI:   redirect,
		CreatedAt:     time.Now(),
	}
	if err := s.CLI.SaveCLIStart(r.Context(), start); err != nil {
		writeJSON(w, http.StatusInternalServerError, errJSON("cli login registration failed"))
		return
	}
	// The dashboard login page completes the approval (W2 shell wires
	// this later; the endpoint contract is stable now).
	writeJSON(w, http.StatusOK, map[string]string{"approval_url": "/cli/approve?state=" + state})
}

// handleCLIApprove mints the single-use code for an authenticated user.
func (s *Server) handleCLIApprove(w http.ResponseWriter, r *http.Request) {
	userID, ok := bearerUserID(r, s.tokens)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, errJSON("authentication required"))
		return
	}
	var req struct {
		State string `json:"state"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.State == "" {
		writeJSON(w, http.StatusBadRequest, errJSON("state is required"))
		return
	}
	start, err := s.CLI.TakeCLIStart(r.Context(), req.State)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, errJSON("unknown or expired cli login"))
		return
	}
	code, err := auth.NewCLIAuthCode(userID, time.Now())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errJSON("code minting failed"))
		return
	}
	if err := s.CLI.SaveCLICode(r.Context(), code, start.CodeChallenge); err != nil {
		writeJSON(w, http.StatusInternalServerError, errJSON("code persistence failed"))
		return
	}
	sep := "?"
	if strings.Contains(start.RedirectURI, "?") {
		sep = "&"
	}
	writeJSON(w, http.StatusOK, map[string]string{
		"redirect_to": fmt.Sprintf("%s%scode=%s&state=%s", start.RedirectURI, sep, code.Code, req.State),
	})
}

// handleCLIToken exchanges code+verifier for the token pair (no bearer
// auth — the code+PKCE verifier is the proof).
func (s *Server) handleCLIToken(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Code         string `json:"code"`
		CodeVerifier string `json:"code_verifier"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, errJSON("invalid json body"))
		return
	}
	res, err := s.CLI.ConsumeCLICode(r.Context(), req.Code, req.CodeVerifier, s.tokens)
	if err != nil {
		writeJSON(w, http.StatusUnauthorized, errJSON("cli token exchange failed"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token":  res.Access.Token,
		"refresh_token": res.Refresh.Token,
		"expires_at":    res.Access.Expires.UTC().Format(time.RFC3339),
		"token_type":    "Bearer",
	})
}

// --- middleware & helpers ---

type contextKey string

const (
	ctxUserID contextKey = "auth.user_id"
)

type contextT = contextAlias

// requireUser enforces a valid Bearer access JWT on /v1 routes.
func (s *Server) requireUser(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		userID, ok := bearerUserID(r, s.tokens)
		if !ok {
			writeJSON(w, http.StatusUnauthorized, errJSON("authentication required"))
			return
		}
		next.ServeHTTP(w, r.WithContext(withUserID(r, userID)))
	})
}

func bearerUserID(r *http.Request, ti *auth.TokenIssuer) (string, bool) {
	h := r.Header.Get("Authorization")
	const prefix = "Bearer "
	if !strings.HasPrefix(h, prefix) {
		return "", false
	}
	token := strings.TrimSpace(strings.TrimPrefix(h, prefix))
	if strings.HasPrefix(token, "sk_") {
		return "", false // sk_ keys are org/project identities, not users
	}
	id, err := ti.VerifyAccess(token)
	if err != nil {
		return "", false
	}
	return id, true
}

func isLoopbackOrDeepLink(redirect string) bool {
	if strings.HasPrefix(redirect, "solti://") {
		return true
	}
	return strings.HasPrefix(redirect, "http://127.0.0.1:") ||
		strings.HasPrefix(redirect, "http://localhost:") ||
		strings.HasPrefix(redirect, "http://[::1]:")
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func errJSON(msg string) map[string]string {
	return map[string]string{"error": msg}
}
