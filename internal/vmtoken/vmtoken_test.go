package vmtoken

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestMintVerifyBurnHappyPath(t *testing.T) {
	store := NewStore(NewMemoryBackend())
	clear, err := store.Mint(context.Background(), "sess-1", DefaultTTL)
	if err != nil {
		t.Fatalf("Mint error = %v", err)
	}
	if len(clear) < 32 {
		t.Fatalf("clear token too short: %q", clear)
	}
	rec, err := store.Verify(context.Background(), clear)
	if err != nil {
		t.Fatalf("Verify error = %v", err)
	}
	if rec.SessionID != "sess-1" || rec.UsedAt != nil {
		t.Fatalf("record = %+v", rec)
	}
	if err := store.Burn(context.Background(), rec.ID, map[string]any{
		"provider": "gcp", "provider_id": "solti-sess-1", "zone": "us-central1-a",
	}); err != nil {
		t.Fatalf("Burn error = %v", err)
	}
	// Single-use (§7.2): replay must fail with ErrUsed.
	if _, err := store.Verify(context.Background(), clear); !errors.Is(err, ErrUsed) {
		t.Fatalf("replay error = %v, want ErrUsed", err)
	}
}

func TestExpiredTokenRejected(t *testing.T) {
	backend := NewMemoryBackend()
	store := NewStore(backend)
	clear, _ := store.Mint(context.Background(), "sess-2", DefaultTTL)
	// Advance the clock past the TTL.
	store.now = func() time.Time { return time.Now().Add(16 * time.Minute) }
	if _, err := store.Verify(context.Background(), clear); !errors.Is(err, ErrExpired) {
		t.Fatalf("expired error = %v, want ErrExpired", err)
	}
}

func TestRotateOnlyWhileUnused(t *testing.T) {
	backend := NewMemoryBackend()
	store := NewStore(backend)
	first, _ := store.Mint(context.Background(), "sess-3", DefaultTTL)
	second, err := store.Mint(context.Background(), "sess-3", DefaultTTL)
	if err != nil {
		t.Fatalf("rotate error = %v", err)
	}
	if first == second {
		t.Fatal("rotate returned the same token")
	}
	// The first token must no longer verify.
	if _, err := store.Verify(context.Background(), first); !errors.Is(err, ErrUnknown) {
		t.Fatalf("old token error = %v, want ErrUnknown", err)
	}
	// After first use, rotation is forbidden (the VM identity is bound).
	rec, _ := store.Verify(context.Background(), second)
	if err := store.Burn(context.Background(), rec.ID, map[string]any{"provider_id": "vm-1"}); err != nil {
		t.Fatalf("Burn error = %v", err)
	}
	if _, err := store.Mint(context.Background(), "sess-3", DefaultTTL); !errors.Is(err, ErrAlreadyBound) {
		t.Fatalf("post-use rotate error = %v, want ErrAlreadyBound", err)
	}
}

func TestUnknownToken(t *testing.T) {
	store := NewStore(NewMemoryBackend())
	if _, err := store.Verify(context.Background(), "soltivm_not-a-real-token"); !errors.Is(err, ErrUnknown) {
		t.Fatalf("unknown error = %v, want ErrUnknown", err)
	}
}

func TestTokenHashShape(t *testing.T) {
	h := TokenHash("abc")
	if len(h) != 32 {
		t.Fatalf("hash len = %d, want 32 (SHA-256)", len(h))
	}
	if !VerifyHash("abc", h) || VerifyHash("abd", h) {
		t.Fatal("VerifyHash mismatch")
	}
}
