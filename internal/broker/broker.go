// Package broker implements the solti-oss credential broker (§7.6,
// W13): at dispatch time (bootstrap-bundle assembly) the control plane
// resolves the run's ${...} secret references, mints per-run scoped
// credentials from the host-IAM identity, and records what was
// minted/injected in `agent_sessions.credential_refs`. Plaintext secret
// material exists only in memory (and the §7.2 bundle); it is never
// logged, persisted, or audited.
package broker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/solti-oss/solti/internal/secretsbox"
)

// Broker modes (config broker.mode, §7.6): none = registry/source
// references only; host_iam = additionally mint per-run credentials
// from the deployment's host-attached IAM identity (decision B-3).
const (
	ModeNone    = "none"
	ModeHostIAM = "host_iam"
)

// Store namespaces. "secrets" is the spec-mandated project registry
// (${secrets.NAME}, §7.6); the external stores extend the same syntax
// with a colon (${vault:NAME}, §7.6 "External secret stores").
const (
	StoreRegistry = "secrets"
	StoreVault    = "vault"
	StoreAWSSM    = "aws_sm"
	StoreGCPSM    = "gcp_sm"
	StoreAzureKV  = "azure_keyvault"
)

// Stores is every resolvable namespace, fixed order for stable audits.
var Stores = []string{StoreRegistry, StoreVault, StoreAWSSM, StoreGCPSM, StoreAzureKV}

// STS bounds (§7.6: "duration = template timeout clamped to the STS
// minimum"; the STS maximum is 12h).
const (
	minSTSDuration = 900 * time.Second
	maxSTSDuration = 12 * time.Hour
	// maxGCPLifetime bounds generateAccessToken (IAM Credentials API
	// hard limit: 12h).
	maxGCPLifetime = 12 * time.Hour
)

// DefaultGCPScopes is used when broker.gcp_scopes is unset.
var DefaultGCPScopes = []string{"https://www.googleapis.com/auth/cloud-platform"}

// ErrMissingSecret marks a reference whose secret does not exist in its
// origin. The error message carries the NAME only — never values.
var ErrMissingSecret = errors.New("broker: referenced secret not found")

// MissingSecretError identifies the absent reference (create-time 404
// mapping; dispatch-time failure reason).
type MissingSecretError struct {
	Store string
	Name  string
}

func (e *MissingSecretError) Error() string {
	return fmt.Sprintf("broker: referenced secret not found: %s", CanonicalRef(e.Store, e.Name))
}

// Ref is one parsed ${store.NAME} / ${store:NAME} reference.
type Ref struct {
	Store string
	Name  string
}

// CanonicalRef renders the reference exactly as templates spell it:
// the spec registry uses a dot (${secrets.NAME}), external stores a
// colon (${vault:NAME}).
func CanonicalRef(store, name string) string {
	if store == StoreRegistry {
		return store + "." + name
	}
	return store + ":" + name
}

// String returns the canonical template spelling.
func (r Ref) String() string { return CanonicalRef(r.Store, r.Name) }

// RegistryStore reads the project secret registry (project_secrets).
// Get returns the SEALED secretsbox value (§12) plus its version
// timestamp (updated_at); the broker unseals it only when referenced.
type RegistryStore interface {
	Get(ctx context.Context, projectID, name string) (sealed string, version time.Time, err error)
}

// SecretSource is one external secret store (§7.6): fetched at dispatch
// for referenced names only, never persisted.
type SecretSource interface {
	// Name is the template namespace (${name:...}).
	Name() string
	// Get fetches one secret. version is store-defined ("latest" is
	// fine); empty when the store has no version notion.
	Get(ctx context.Context, name string) (value []byte, version string, err error)
}

// CredentialRef is one agent_sessions.credential_refs audit entry
// (§7.6: kind, store/role ref, version, sha256, scope, expiry — never
// secret material).
type CredentialRef struct {
	Kind    string `json:"kind"`              // secret | aws_sts | gcp_token | azure_passthrough
	Store   string `json:"store,omitempty"`   // secrets | vault | aws_sm | gcp_sm | azure_keyvault
	Name    string `json:"name,omitempty"`    // referenced secret name
	Ref     string `json:"ref,omitempty"`     // role ARN / service account (minted)
	Version string `json:"version,omitempty"` // registry updated_at / store version
	SHA256  string `json:"sha256,omitempty"`  // hex sha256 of the resolved plaintext
	Scope   any    `json:"scope,omitempty"`   // mint scope (tags/duration, scopes/lifetime)
	Expiry  string `json:"expiry,omitempty"`  // RFC3339 credential expiry
}

// Broker is the §7.6 dispatch-time resolver + minter. All remote
// collaborators are interfaces; production wiring lives in
// api/cmd/solti-api (config-driven), tests use fakes.
type Broker struct {
	// Mode gates host-IAM minting (none = resolve references only).
	Mode string
	// Cloud is the deployment cloud (deployment.cloud): aws | gcp |
	// azure. Empty → minting is a no-op even in host_iam mode.
	Cloud string
	// AWSRoleARN is the role assumed per run (broker.aws_role_arn).
	AWSRoleARN string
	// GCPServiceAccount is the identity impersonated per run.
	GCPServiceAccount string
	// GCPScopes bound into the minted access token; default
	// DefaultGCPScopes.
	GCPScopes []string
	// Registry is the project_secrets store; required when templates
	// use ${secrets.NAME}.
	Registry RegistryStore
	// Sources are the configured external stores by namespace.
	Sources map[string]SecretSource
	// AWS/GCP are the host-IAM minters (nil minters fail closed).
	AWS AWSMinter
	GCP GCPMinter
	// Sealer opens registry values (§12); nil fails closed on registry
	// references.
	Sealer *secretsbox.Sealer
}

// New builds a broker with defaults.
func New() *Broker {
	return &Broker{Mode: ModeNone}
}

// hashHex is the audit sha256 over a resolved plaintext value.
func hashHex(value []byte) string {
	sum := sha256.Sum256(value)
	return hex.EncodeToString(sum[:])
}

// References returns the sorted, deduplicated references in env
// (template spelling preserved via Ref.String). Values that merely
// look like shell ${VAR} expansions are not references and stay
// untouched.
func References(env map[string]string) []Ref {
	seen := map[Ref]bool{}
	var out []Ref
	for _, value := range env {
		for _, ref := range parseValueRefs(value) {
			if !seen[ref] {
				seen[ref] = true
				out = append(out, ref)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Store != out[j].Store {
			return out[i].Store < out[j].Store
		}
		return out[i].Name < out[j].Name
	})
	return out
}

// Resolve substitutes every reference in env with its origin's current
// value (§7.6: ONLY referenced secrets are fetched; registry values are
// unsealed here, never stored). Returns the resolved env copy and the
// audit entries for what was injected. env without references is
// returned as-is with a nil audit.
func (b *Broker) Resolve(ctx context.Context, projectID string, env map[string]string) (map[string]string, []CredentialRef, error) {
	refs := References(env)
	if len(refs) == 0 {
		return env, nil, nil
	}
	resolved := map[string]string{}
	audit := make([]CredentialRef, 0, len(refs))
	for _, ref := range refs {
		value, version, err := b.fetch(ctx, projectID, ref)
		if err != nil {
			return nil, nil, err
		}
		resolved[ref.String()] = string(value)
		audit = append(audit, CredentialRef{
			Kind:    "secret",
			Store:   ref.Store,
			Name:    ref.Name,
			Version: version,
			SHA256:  hashHex(value),
		})
	}
	out, err := Substitute(env, resolved)
	if err != nil {
		return nil, nil, err
	}
	return out, audit, nil
}

// fetch reads one referenced secret from its origin. Registry values
// come back sealed and are unsealed here (§12); external stores are
// fetched at dispatch and never persisted (§7.6).
func (b *Broker) fetch(ctx context.Context, projectID string, ref Ref) ([]byte, string, error) {
	switch ref.Store {
	case StoreRegistry:
		if b.Registry == nil {
			return nil, "", fmt.Errorf("broker: no project secret registry configured")
		}
		if b.Sealer == nil {
			return nil, "", fmt.Errorf("broker: secretsbox sealer unavailable (SOLTI_SECRETS_KEY unset)")
		}
		sealed, version, err := b.Registry.Get(ctx, projectID, ref.Name)
		if err != nil {
			return nil, "", err
		}
		open, err := b.Sealer.Open(sealed)
		if err != nil {
			return nil, "", fmt.Errorf("broker: unseal %s: %w", ref.String(), err)
		}
		ver := ""
		if !version.IsZero() {
			ver = version.UTC().Format(time.RFC3339)
		}
		return open, ver, nil
	default:
		src, ok := b.Sources[ref.Store]
		if !ok {
			return nil, "", fmt.Errorf("broker: secret store %q is not configured", ref.Store)
		}
		value, version, err := src.Get(ctx, ref.Name)
		if err != nil {
			if errors.Is(err, ErrMissingSecret) {
				return nil, "", &MissingSecretError{Store: ref.Store, Name: ref.Name}
			}
			return nil, "", fmt.Errorf("broker: fetch %s: %w", ref.String(), err)
		}
		return value, version, nil
	}
}

// Mint mints the per-run host-IAM credential (§7.6 table) when
// broker.mode=host_iam and the deployment cloud matches. Returns the
// credential env to merge into the bundle plus the audit entries:
// AWS STS AssumeRole (session tags solti:session_id /
// solti:cron_session_id, duration clamped to the STS minimum), GCP
// generateAccessToken (lifetime = min(timeout, 12h), scopes), Azure =
// documented passthrough (§7.6 asymmetry, owner-accepted).
func (b *Broker) Mint(ctx context.Context, sessionID, cronSessionID string, timeout time.Duration) (map[string]string, []CredentialRef, error) {
	if b.Mode != ModeHostIAM {
		return nil, nil, nil
	}
	switch b.Cloud {
	case "aws":
		return b.mintAWS(ctx, sessionID, cronSessionID, timeout)
	case "gcp":
		return b.mintGCP(ctx, timeout)
	case "azure":
		return nil, []CredentialRef{azurePassthroughRef()}, nil
	default:
		return nil, nil, nil
	}
}

func (b *Broker) mintAWS(ctx context.Context, sessionID, cronSessionID string, timeout time.Duration) (map[string]string, []CredentialRef, error) {
	if b.AWS == nil {
		return nil, nil, fmt.Errorf("broker: host_iam mode requires an AWS STS minter for cloud=aws")
	}
	duration := timeout
	if duration < minSTSDuration {
		duration = minSTSDuration
	}
	if duration > maxSTSDuration {
		duration = maxSTSDuration
	}
	tags := map[string]string{"solti:session_id": sessionID}
	if cronSessionID != "" {
		tags["solti:cron_session_id"] = cronSessionID
	}
	creds, err := b.AWS.AssumeRole(ctx, AssumeRoleRequest{
		RoleARN:       b.AWSRoleARN,
		SessionID:     sessionID,
		CronSessionID: cronSessionID,
		Tags:          tags,
		Duration:      duration,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("broker: assume role: %w", err)
	}
	expiry := ""
	if !creds.Expiration.IsZero() {
		expiry = creds.Expiration.UTC().Format(time.RFC3339)
	}
	audit := CredentialRef{
		Kind:   "aws_sts",
		Ref:    b.AWSRoleARN,
		Scope:  map[string]any{"session_tags": tags, "duration_seconds": int(duration.Seconds())},
		Expiry: expiry,
	}
	return map[string]string{
		"AWS_ACCESS_KEY_ID":     creds.AccessKeyID,
		"AWS_SECRET_ACCESS_KEY": creds.SecretAccessKey,
		"AWS_SESSION_TOKEN":     creds.SessionToken,
	}, []CredentialRef{audit}, nil
}

func (b *Broker) mintGCP(ctx context.Context, timeout time.Duration) (map[string]string, []CredentialRef, error) {
	if b.GCP == nil {
		return nil, nil, fmt.Errorf("broker: host_iam mode requires a GCP token minter for cloud=gcp")
	}
	lifetime := timeout
	if lifetime > maxGCPLifetime {
		lifetime = maxGCPLifetime
	}
	scopes := b.GCPScopes
	if len(scopes) == 0 {
		scopes = DefaultGCPScopes
	}
	tok, err := b.GCP.GenerateAccessToken(ctx, AccessTokenRequest{
		ServiceAccount: b.GCPServiceAccount,
		Scopes:         scopes,
		Lifetime:       lifetime,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("broker: generate access token: %w", err)
	}
	expiry := ""
	if !tok.Expiry.IsZero() {
		expiry = tok.Expiry.UTC().Format(time.RFC3339)
	}
	audit := CredentialRef{
		Kind:   "gcp_token",
		Ref:    b.GCPServiceAccount,
		Scope:  map[string]any{"scopes": scopes, "lifetime_seconds": int(lifetime.Seconds())},
		Expiry: expiry,
	}
	return map[string]string{"GOOGLE_OAUTH_ACCESS_TOKEN": tok.Token}, []CredentialRef{audit}, nil
}

func azurePassthroughRef() CredentialRef {
	return CredentialRef{
		Kind:  "azure_passthrough",
		Ref:   "azure:passthrough",
		Scope: map[string]any{"note": "no per-session mint; host-assigned identity is used as-is (§7.6 asymmetry, owner-accepted)"},
	}
}

// RegistryRefsOf validates and lists the registry references in env —
// used by the create path to fail closed when a referenced
// ${secrets.NAME} is absent (§7.6 reference validation).
func RegistryRefsOf(env map[string]string) []Ref {
	var out []Ref
	for _, ref := range References(env) {
		if ref.Store == StoreRegistry {
			out = append(out, ref)
		}
	}
	return out
}

// UnknownStoreError marks a reference to a store namespace this
// deployment does not resolve.
type UnknownStoreError struct {
	Store string
}

func (e *UnknownStoreError) Error() string {
	return fmt.Sprintf("broker: unknown secret store %q (known: %s)", e.Store, strings.Join(Stores, ", "))
}
