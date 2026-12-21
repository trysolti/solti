package auth

import (
	"context"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"
)

// CLI flow server side (solti-oss spec §4): /auth/cli/start registers a
// pending authorization (state → code_challenge + loopback redirect),
// the dashboard login approves it, and /auth/cli/token consumes the
// single-use authorization code together with the code_verifier.
// Pending entries expire; codes are single-use.

const (
	cliPendingTTL  = 10 * time.Minute
	cliCodeTTL     = 2 * time.Minute
	cliCodeByteLen = 32
)

// ErrCLIAuthUnknown marks an unknown/expired state or code.
var ErrCLIAuthUnknown = errors.New("auth: unknown or expired cli authorization")

// ErrCLIAuthUsed marks a replayed single-use code.
var ErrCLIAuthUsed = errors.New("auth: cli authorization code already used")

// ErrCLIVerifierMismatch marks a failed PKCE challenge check.
var ErrCLIVerifierMismatch = errors.New("auth: pkce code_verifier does not match challenge")

// CLIStart is the payload registered at /auth/cli/start.
type CLIStart struct {
	State         string
	CodeChallenge string
	RedirectURI   string // loopback http://127.0.0.1:<port>/callback or solti://link
	CreatedAt     time.Time
}

// CLIAuthCode is minted when the user approves the login, bound to the
// approving user, and handed to the loopback redirect.
type CLIAuthCode struct {
	Code      string
	UserID    string
	ExpiresAt time.Time
}

// NewCLIAuthCode mints a fresh single-use code bound to userID.
func NewCLIAuthCode(userID string, now time.Time) (CLIAuthCode, error) {
	buf := make([]byte, cliCodeByteLen)
	if _, err := io.ReadFull(reader, buf); err != nil {
		return CLIAuthCode{}, fmt.Errorf("auth: cli code generation failed: %w", err)
	}
	return CLIAuthCode{
		Code:      base64.RawURLEncoding.EncodeToString(buf),
		UserID:    userID,
		ExpiresAt: now.Add(cliCodeTTL),
	}, nil
}

// CLIAuthResult is the outcome of a successful /auth/cli/token exchange.
type CLIAuthResult struct {
	Access  AccessToken
	Refresh RefreshToken
}

// CLIAuthStore tracks pending CLI authorizations. Production backings
// persist across API replicas; the in-memory variant below serves
// single-process deployments and tests.
type CLIAuthStore interface {
	// SaveCLIStart registers a pending start; overwrites on state
	// collision (new start beats stale one).
	SaveCLIStart(ctx context.Context, start CLIStart) error
	// TakeCLIStart pops the pending start for state (single-use lookup
	// on approval).
	TakeCLIStart(ctx context.Context, state string) (CLIStart, error)
	// SaveCLICode binds a minted authorization code to its challenge.
	SaveCLICode(ctx context.Context, code CLIAuthCode, challenge string) error
	// ConsumeCLICode exchanges code+verifier for the token pair; errors
	// are ErrCLIAuthUnknown / ErrCLIAuthUsed / ErrCLIVerifierMismatch.
	ConsumeCLICode(ctx context.Context, code, verifier string, ti *TokenIssuer) (CLIAuthResult, error)
}

// MemoryCLIAuthStore is a mutex-protected in-process CLIAuthStore.
type MemoryCLIAuthStore struct {
	mu     sync.Mutex
	starts map[string]cliStartEntry
	codes  map[string]cliCodeEntry
	now    func() time.Time
}

type cliStartEntry struct {
	start     CLIStart
	createdAt time.Time
}

type cliCodeEntry struct {
	challenge string
	userID    string
	expiresAt time.Time
	used      bool
}

// NewMemoryCLIAuthStore builds an empty in-memory store.
func NewMemoryCLIAuthStore() *MemoryCLIAuthStore {
	return &MemoryCLIAuthStore{
		starts: map[string]cliStartEntry{},
		codes:  map[string]cliCodeEntry{},
		now:    time.Now,
	}
}

// SaveCLIStart implements CLIAuthStore.
func (m *MemoryCLIAuthStore) SaveCLIStart(_ context.Context, start CLIStart) error {
	if start.State == "" || start.CodeChallenge == "" || start.RedirectURI == "" {
		return errors.New("auth: cli start missing state/challenge/redirect")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.starts[start.State] = cliStartEntry{start: start, createdAt: m.now()}
	return nil
}

// TakeCLIStart implements CLIAuthStore (single-use pop).
func (m *MemoryCLIAuthStore) TakeCLIStart(_ context.Context, state string) (CLIStart, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	entry, ok := m.starts[state]
	if !ok || m.now().Sub(entry.createdAt) > cliPendingTTL {
		delete(m.starts, state)
		return CLIStart{}, ErrCLIAuthUnknown
	}
	delete(m.starts, state)
	return entry.start, nil
}

// SaveCLICode implements CLIAuthStore.
func (m *MemoryCLIAuthStore) SaveCLICode(_ context.Context, code CLIAuthCode, challenge string) error {
	if code.Code == "" {
		return errors.New("auth: empty cli code")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.codes[code.Code] = cliCodeEntry{
		challenge: challenge,
		userID:    code.UserID,
		expiresAt: code.ExpiresAt,
	}
	return nil
}

// ConsumeCLICode implements CLIAuthStore: constant-time code lookup,
// single-use enforcement, expiry, and PKCE S256 verification; on success
// it issues the bound user's token pair.
func (m *MemoryCLIAuthStore) ConsumeCLICode(_ context.Context, code, verifier string, ti *TokenIssuer) (CLIAuthResult, error) {
	if ti == nil {
		return CLIAuthResult{}, errors.New("auth: nil token issuer")
	}
	m.mu.Lock()
	var entry cliCodeEntry
	var found bool
	for k, v := range m.codes {
		if subtle.ConstantTimeCompare([]byte(k), []byte(code)) == 1 {
			entry, found = v, true
			break
		}
	}
	if !found {
		m.mu.Unlock()
		return CLIAuthResult{}, ErrCLIAuthUnknown
	}
	if entry.used {
		m.mu.Unlock()
		return CLIAuthResult{}, ErrCLIAuthUsed
	}
	if m.now().After(entry.expiresAt) {
		delete(m.codes, code)
		m.mu.Unlock()
		return CLIAuthResult{}, ErrCLIAuthUnknown
	}
	entry.used = true
	m.codes[code] = entry
	m.mu.Unlock()

	if !ValidateCodeVerifier(verifier) || CodeChallengeS256(verifier) != entry.challenge {
		return CLIAuthResult{}, ErrCLIVerifierMismatch
	}
	access, err := ti.IssueAccess(entry.userID)
	if err != nil {
		return CLIAuthResult{}, err
	}
	refresh, err := ti.IssueRefresh(entry.userID)
	if err != nil {
		return CLIAuthResult{}, err
	}
	return CLIAuthResult{Access: access, Refresh: refresh}, nil
}
