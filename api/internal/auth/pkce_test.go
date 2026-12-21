package auth

import (
	"testing"
)

func TestCodeChallengeS256Vector(t *testing.T) {
	// RFC 7636 appendix B test vector: verifier → challenge.
	verifier := "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	want := "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"
	if got := CodeChallengeS256(verifier); got != want {
		t.Fatalf("CodeChallengeS256 = %q, want %q", got, want)
	}
}

func TestNewCodeVerifierShape(t *testing.T) {
	v, err := NewCodeVerifier()
	if err != nil {
		t.Fatalf("NewCodeVerifier error = %v", err)
	}
	if !ValidateCodeVerifier(v) {
		t.Fatalf("generated verifier %q fails validation", v)
	}
	// challenge derives deterministically
	if CodeChallengeS256(v) != CodeChallengeS256(v) {
		t.Fatal("challenge not deterministic")
	}
}

func TestValidateCodeVerifierBounds(t *testing.T) {
	valid := make([]byte, 43)
	for i := range valid {
		valid[i] = 'a'
	}
	if !ValidateCodeVerifier(string(valid)) {
		t.Fatal("43-char verifier rejected, want valid")
	}
	long := make([]byte, 128)
	for i := range long {
		long[i] = 'a'
	}
	if !ValidateCodeVerifier(string(long)) {
		t.Fatal("128-char verifier rejected, want valid")
	}
	tooShort := valid[:42]
	if ValidateCodeVerifier(string(tooShort)) {
		t.Fatal("42-char verifier accepted, want invalid")
	}
	tooLong := append(long, 'a')
	if ValidateCodeVerifier(string(tooLong)) {
		t.Fatal("129-char verifier accepted, want invalid")
	}
	if ValidateCodeVerifier("has space padding_to_43_chars_____________________x") {
		t.Fatal("verifier with space accepted, want invalid")
	}
}

func TestNewStateUnique(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 50; i++ {
		s, err := NewState()
		if err != nil {
			t.Fatalf("NewState error = %v", err)
		}
		if seen[s] {
			t.Fatalf("duplicate state %q", s)
		}
		seen[s] = true
	}
}
