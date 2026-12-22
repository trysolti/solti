package secretsbox

import (
	"testing"
)

func testSealer(t *testing.T) *Sealer {
	t.Helper()
	s, err := New([]byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatalf("New error = %v", err)
	}
	return s
}

func TestSealOpenRoundTrip(t *testing.T) {
	s := testSealer(t)
	secret := []byte(`{"OPENAI_API_KEY":"sk-supersecret"}`)
	sealed, err := s.Seal(secret)
	if err != nil {
		t.Fatalf("Seal error = %v", err)
	}
	if sealed == string(secret) {
		t.Fatal("sealed form equals the plaintext")
	}
	opened, err := s.Open(sealed)
	if err != nil {
		t.Fatalf("Open error = %v", err)
	}
	if string(opened) != string(secret) {
		t.Fatalf("round trip mismatch: %q", opened)
	}
}

func TestSealIsRandomized(t *testing.T) {
	s := testSealer(t)
	a, _ := s.Seal([]byte("same plaintext"))
	b, _ := s.Seal([]byte("same plaintext"))
	if a == b {
		t.Fatal("two seals of the same plaintext are identical (nonce reuse?)")
	}
}

func TestOpenRejectsTamperedAndGarbage(t *testing.T) {
	s := testSealer(t)
	sealed, _ := s.Seal([]byte("payload"))
	// Flip one ciphertext byte.
	tampered := []byte(sealed)
	tampered[len(tampered)-3] ^= 0xFF
	if _, err := s.Open(string(tampered)); err == nil {
		t.Fatal("tampered box opened, want rejection")
	}
	for _, bad := range []string{"", "not-base64!!", "c2hvcnQ="} {
		if _, err := s.Open(bad); err == nil {
			t.Fatalf("garbage %q opened, want ErrNotSealed", bad)
		}
	}
}

func TestWrongKeyFails(t *testing.T) {
	s1, _ := New([]byte("key-one-0123456789abcdef01234567"))
	s2, _ := New([]byte("key-two-0123456789abcdef01234567"))
	sealed, _ := s1.Seal([]byte("secret"))
	if _, err := s2.Open(sealed); err == nil {
		t.Fatal("box opened with the wrong key, want rejection")
	}
	if _, err := New(nil); err == nil {
		t.Fatal("empty key accepted, want error")
	}
}
