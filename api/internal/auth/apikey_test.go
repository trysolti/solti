package auth

import (
	"bytes"
	"strings"
	"testing"
)

func TestMintAPIKeyShape(t *testing.T) {
	token, hash, err := MintAPIKey()
	if err != nil {
		t.Fatalf("MintAPIKey error = %v", err)
	}
	if len(token) != TotalLen {
		t.Fatalf("token length = %d, want %d", len(token), TotalLen)
	}
	if !strings.HasPrefix(token, "sk_") {
		t.Fatalf("token = %q, want sk_ prefix", token)
	}
	if !skTokenRe.MatchString(token) {
		t.Fatalf("token = %q, fails format regex", token)
	}
	if len(hash) != 32 {
		t.Fatalf("hash length = %d, want 32 (sha256)", len(hash))
	}
}

func TestMintAPIKeyUnique(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 100; i++ {
		token, _, err := MintAPIKey()
		if err != nil {
			t.Fatalf("MintAPIKey error = %v", err)
		}
		if seen[token] {
			t.Fatalf("duplicate token %q minted", token)
		}
		seen[token] = true
	}
}

func TestAPIKeyHashVerify(t *testing.T) {
	token, hash, err := MintAPIKey()
	if err != nil {
		t.Fatalf("MintAPIKey error = %v", err)
	}
	if !VerifyAPIKeyHash(token, hash) {
		t.Fatal("VerifyAPIKeyHash(correct token) = false, want true")
	}
	if VerifyAPIKeyHash(token, bytes.Repeat([]byte{0}, 32)) {
		t.Fatal("VerifyAPIKeyHash(wrong hash) = true, want false")
	}
	other, _, err := MintAPIKey()
	if err != nil {
		t.Fatalf("MintAPIKey error = %v", err)
	}
	if VerifyAPIKeyHash(other, hash) {
		t.Fatal("VerifyAPIKeyHash(other token, stored hash) = true, want false")
	}
}

func TestAPIKeyPrefix(t *testing.T) {
	token := "sk_" + strings.Repeat("a", SecretLen)
	want := token[:PrefixLen]
	if got := APIKeyPrefix(token); got != want {
		t.Fatalf("APIKeyPrefix = %q, want %q", got, want)
	}
	if got := APIKeyPrefix("sk_short"); got != "sk_short" {
		t.Fatalf("APIKeyPrefix(short) = %q, want the token head", got)
	}
}

func TestValidateAPIKeyFormat(t *testing.T) {
	good := "sk_" + strings.Repeat("Z9", 17) + "A" // 35 chars
	if err := ValidateAPIKeyFormat(good); err != nil {
		t.Fatalf("ValidateAPIKeyFormat(good) error = %v", err)
	}
	bad := []string{
		"",
		"sk_short",
		"pk_" + strings.Repeat("a", 35),
		"sk_" + strings.Repeat("a", 34),
		"sk_" + strings.Repeat("a", 36),
		"sk_" + strings.Repeat("a", 34) + "!", // non-alphabet char
	}
	for _, tok := range bad {
		if err := ValidateAPIKeyFormat(tok); err == nil {
			t.Fatalf("ValidateAPIKeyFormat(%q) = nil, want error", tok)
		}
	}
}
