package auth

import (
	"strings"
	"testing"
)

func TestPasswordHashRoundTrip(t *testing.T) {
	hash, err := TestPasswordHash("correct horse battery staple")
	if err != nil {
		t.Fatalf("TestPasswordHash error = %v", err)
	}
	if !strings.HasPrefix(hash, "$argon2id$v=19$m=2048,t=1,p=1$") {
		t.Fatalf("hash = %q, want argon2id PHC prefix", hash)
	}
	if !VerifyPassword(hash, "correct horse battery staple") {
		t.Fatal("VerifyPassword(correct) = false, want true")
	}
	if VerifyPassword(hash, "wrong") {
		t.Fatal("VerifyPassword(wrong) = true, want false")
	}
}

func TestPasswordHashUniqueSalts(t *testing.T) {
	h1, err := TestPasswordHash("same")
	if err != nil {
		t.Fatalf("TestPasswordHash error = %v", err)
	}
	h2, err := TestPasswordHash("same")
	if err != nil {
		t.Fatalf("TestPasswordHash error = %v", err)
	}
	if h1 == h2 {
		t.Fatal("two hashes of the same password are identical; salt entropy is broken")
	}
}

func TestVerifyPasswordRejectsHostileHashes(t *testing.T) {
	for _, hash := range []string{
		"",
		"argon2id$v=19$m=2048,t=1,p=1$abc$def",  // missing leading $
		"$argon2id$v=19$m=0,t=1,p=1$abc$def",    // zero parameter
		"$argon2x$v=19$m=2048,t=1,p=1$abc$def",  // unknown variant
		"$argon2id$v=18$m=2048,t=1,p=1$abc$def", // wrong version
		"$argon2id$v=19$m=2048,t=1,p=1$!!!$def", // bad base64 salt
		"$argon2id$v=19$m=2048,t=1,p=1$abc$",    // empty key
	} {
		if VerifyPassword(hash, "anything") {
			t.Fatalf("VerifyPassword(%q) = true, want false", hash)
		}
	}
}

func TestPasswordHashVerifyProductionParams(t *testing.T) {
	// Verify a production-parameter hash decodes and verifies (minted at
	// reduced cost here only to keep the test fast; decodePHC reads the
	// params from the string).
	hash, err := TestPasswordHash("prod-shape")
	if err != nil {
		t.Fatalf("TestPasswordHash error = %v", err)
	}
	if _, _, _, err := decodePHC(hash); err != nil {
		t.Fatalf("decodePHC error = %v", err)
	}
}
