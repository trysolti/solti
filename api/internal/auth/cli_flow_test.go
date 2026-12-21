package auth

import (
	"context"
	"errors"
	"testing"
	"time"
)

func newFlowFixture(t *testing.T) (*MemoryCLIAuthStore, *TokenIssuer) {
	t.Helper()
	store := NewMemoryCLIAuthStore()
	ti := newTestIssuer(t)
	return store, ti
}

func startLogin(t *testing.T, store *MemoryCLIAuthStore) (CLIStart, string) {
	t.Helper()
	verifier, err := NewCodeVerifier()
	if err != nil {
		t.Fatalf("NewCodeVerifier error = %v", err)
	}
	challenge := CodeChallengeS256(verifier)
	start := CLIStart{
		State:         mustState(t),
		CodeChallenge: challenge,
		RedirectURI:   "http://127.0.0.1:53321/callback",
	}
	if err := store.SaveCLIStart(context.Background(), start); err != nil {
		t.Fatalf("SaveCLIStart error = %v", err)
	}
	return start, verifier
}

func mustState(t *testing.T) string {
	t.Helper()
	s, err := NewState()
	if err != nil {
		t.Fatalf("NewState error = %v", err)
	}
	return s
}

func TestCLIFlowHappyPathLoopback(t *testing.T) {
	store, ti := newFlowFixture(t)
	start, verifier := startLogin(t, store)

	// CLI opened the browser; approval pops the pending start once.
	popped, err := store.TakeCLIStart(context.Background(), start.State)
	if err != nil {
		t.Fatalf("TakeCLIStart error = %v", err)
	}
	if popped.CodeChallenge != start.CodeChallenge {
		t.Fatal("popped start challenge differs from registered challenge")
	}

	// Approval mints a single-use code bound to the approving user.
	code, err := NewCLIAuthCode("user-42", time.Now())
	if err != nil {
		t.Fatalf("NewCLIAuthCode error = %v", err)
	}
	if err := store.SaveCLICode(context.Background(), code, popped.CodeChallenge); err != nil {
		t.Fatalf("SaveCLICode error = %v", err)
	}

	res, err := store.ConsumeCLICode(context.Background(), code.Code, verifier, ti)
	if err != nil {
		t.Fatalf("ConsumeCLICode error = %v", err)
	}
	if res.Access.UserID != "user-42" || res.Refresh.UserID != "user-42" {
		t.Fatalf("token subjects = %q/%q, want user-42", res.Access.UserID, res.Refresh.UserID)
	}
	if _, err := ti.VerifyAccess(res.Access.Token); err != nil {
		t.Fatalf("issued access token fails verification: %v", err)
	}
	if _, err := ti.VerifyRefresh(res.Refresh.Token); err != nil {
		t.Fatalf("issued refresh token fails verification: %v", err)
	}
}

func TestCLIFlowCodeSingleUse(t *testing.T) {
	store, ti := newFlowFixture(t)
	start, verifier := startLogin(t, store)
	popped, err := store.TakeCLIStart(context.Background(), start.State)
	if err != nil {
		t.Fatalf("TakeCLIStart error = %v", err)
	}
	code, err := NewCLIAuthCode("user-1", time.Now())
	if err != nil {
		t.Fatalf("NewCLIAuthCode error = %v", err)
	}
	if err := store.SaveCLICode(context.Background(), code, popped.CodeChallenge); err != nil {
		t.Fatalf("SaveCLICode error = %v", err)
	}
	if _, err := store.ConsumeCLICode(context.Background(), code.Code, verifier, ti); err != nil {
		t.Fatalf("first exchange error = %v", err)
	}
	if _, err := store.ConsumeCLICode(context.Background(), code.Code, verifier, ti); !errors.Is(err, ErrCLIAuthUsed) {
		t.Fatalf("replayed exchange error = %v, want ErrCLIAuthUsed", err)
	}
}

func TestCLIFlowVerifierMismatch(t *testing.T) {
	store, ti := newFlowFixture(t)
	start, _ := startLogin(t, store)
	popped, err := store.TakeCLIStart(context.Background(), start.State)
	if err != nil {
		t.Fatalf("TakeCLIStart error = %v", err)
	}
	code, err := NewCLIAuthCode("user-1", time.Now())
	if err != nil {
		t.Fatalf("NewCLIAuthCode error = %v", err)
	}
	if err := store.SaveCLICode(context.Background(), code, popped.CodeChallenge); err != nil {
		t.Fatalf("SaveCLICode error = %v", err)
	}
	other, err := NewCodeVerifier()
	if err != nil {
		t.Fatalf("NewCodeVerifier error = %v", err)
	}
	if _, err := store.ConsumeCLICode(context.Background(), code.Code, other, ti); !errors.Is(err, ErrCLIVerifierMismatch) {
		t.Fatalf("mismatched verifier error = %v, want ErrCLIVerifierMismatch", err)
	}
}

func TestCLIFlowExpiredCode(t *testing.T) {
	store, ti := newFlowFixture(t)
	start, verifier := startLogin(t, store)
	popped, err := store.TakeCLIStart(context.Background(), start.State)
	if err != nil {
		t.Fatalf("TakeCLIStart error = %v", err)
	}
	code, err := NewCLIAuthCode("user-1", time.Now().Add(-cliCodeTTL-time.Second))
	if err != nil {
		t.Fatalf("NewCLIAuthCode error = %v", err)
	}
	if err := store.SaveCLICode(context.Background(), code, popped.CodeChallenge); err != nil {
		t.Fatalf("SaveCLICode error = %v", err)
	}
	if _, err := store.ConsumeCLICode(context.Background(), code.Code, verifier, ti); !errors.Is(err, ErrCLIAuthUnknown) {
		t.Fatalf("expired code error = %v, want ErrCLIAuthUnknown", err)
	}
}

func TestCLIFlowUnknownStateAndCode(t *testing.T) {
	store, _ := newFlowFixture(t)
	if _, err := store.TakeCLIStart(context.Background(), "nope"); !errors.Is(err, ErrCLIAuthUnknown) {
		t.Fatalf("unknown state error = %v, want ErrCLIAuthUnknown", err)
	}
	if _, err := store.ConsumeCLICode(context.Background(), "ghost", "verifier", newTestIssuer(t)); !errors.Is(err, ErrCLIAuthUnknown) {
		t.Fatalf("unknown code error = %v, want ErrCLIAuthUnknown", err)
	}
}
