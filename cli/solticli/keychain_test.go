// Keychain credential-store tests (spec §4): fake-backend round trips,
// the pointer-file contract (no tokens at rest on disk), and the
// 0600-file fallback when no backend exists.
package solticli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeBackend is an in-memory keychain (no real OS calls in tests).
func fakeBackend(t *testing.T, store map[string]string) *keychainBackend {
	t.Helper()
	return &keychainBackend{
		name: "security",
		run: func(args []string, stdin string) (string, error) {
			switch {
			case args[0] == "add-generic-password":
				// The security backend passes the secret via -w (stdin is
				// the secret-tool path).
				store[accountOf(args)] = argOf(args, "-w")
				return "", nil
			case args[0] == "find-generic-password":
				v, ok := store[accountOf(args)]
				if !ok {
					return "The specified item could not be found in the keychain.", os.ErrNotExist
				}
				return v, nil
			case args[0] == "delete-generic-password":
				delete(store, accountOf(args))
				return "", nil
			}
			t.Fatalf("unexpected security call: %v", args)
			return "", nil
		},
		available: func() bool { return true },
	}
}

// argOf extracts the value after the named flag.
func argOf(args []string, flag string) string {
	for i, a := range args {
		if a == flag && i+1 < len(args) {
			return args[i+1]
		}
	}
	return ""
}

// accountOf extracts the -a argument.
func accountOf(args []string) string {
	for i, a := range args {
		if a == "-a" && i+1 < len(args) {
			return args[i+1]
		}
	}
	return ""
}

func TestKeychainStoreLoadDelete(t *testing.T) {
	store := map[string]string{}
	b := fakeBackend(t, store)
	const account = "https://api.example.com"
	if err := keychainStore(b, account, `{"api_url":"https://api.example.com","access_token":"tok"}`); err != nil {
		t.Fatalf("keychainStore: %v", err)
	}
	got, err := keychainLoad(b, account)
	if err != nil {
		t.Fatalf("keychainLoad: %v", err)
	}
	if !strings.Contains(got, "access_token") {
		t.Fatalf("load = %q", got)
	}
	if err := keychainDelete(b, account); err != nil {
		t.Fatalf("keychainDelete: %v", err)
	}
	got, err = keychainLoad(b, account)
	if err != nil {
		t.Fatalf("keychainLoad after delete: %v", err)
	}
	if got != "" {
		t.Fatalf("entry survived delete: %q", got)
	}
}

func TestKeychainLoadMissingEntry(t *testing.T) {
	b := fakeBackend(t, map[string]string{})
	got, err := keychainLoad(b, "absent")
	if err != nil {
		t.Fatalf("missing entry must resolve empty (got err %v)", err)
	}
	if got != "" {
		t.Fatalf("got %q", got)
	}
}

func TestSaveCredentialsKeychainPointerFile(t *testing.T) {
	// The keychain path is exercised by faking the platform backend and
	// intercepting keychain() via the availability seam: install our
	// fake as the resolved backend.
	store := map[string]string{}
	b := fakeBackend(t, store)
	origKeychain := keychainForTest
	keychainForTest = func() *keychainBackend { return b }
	t.Cleanup(func() { keychainForTest = origKeychain })

	dir := t.TempDir()
	path := filepath.Join(dir, ".solti", "credentials.json")
	creds := Credentials{APIURL: "https://api.example.com", AccessToken: "tok-1", RefreshToken: "ref-1"}
	if err := SaveCredentials(path, creds); err != nil {
		t.Fatalf("SaveCredentials: %v", err)
	}
	// The secret is IN the keychain (keyed by API URL)…
	if _, ok := store["https://api.example.com"]; !ok {
		t.Fatal("keychain entry missing")
	}
	// …and the file carries the pointer WITHOUT tokens.
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read file: %v", err)
	}
	if strings.Contains(string(body), "tok-1") || strings.Contains(string(body), "ref-1") {
		t.Fatalf("pointer file leaked tokens: %s", body)
	}
	if !strings.Contains(string(body), `"keychain": true`) {
		t.Fatalf("pointer file missing keychain flag: %s", body)
	}
	fi, _ := os.Stat(path)
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("file mode = %v", fi.Mode().Perm())
	}
	// LoadCredentials resolves through the keychain.
	got, err := LoadCredentials(path)
	if err != nil {
		t.Fatalf("LoadCredentials: %v", err)
	}
	if got.AccessToken != "tok-1" || got.RefreshToken != "ref-1" || got.APIURL != "https://api.example.com" {
		t.Fatalf("creds = %+v", got)
	}
}

func TestSaveCredentialsFileFallback(t *testing.T) {
	// No keychain backend: tokens land in the 0600 file.
	origKeychain := keychainForTest
	keychainForTest = func() *keychainBackend { return nil }
	t.Cleanup(func() { keychainForTest = origKeychain })

	dir := t.TempDir()
	path := filepath.Join(dir, ".solti", "credentials.json")
	creds := Credentials{APIURL: "https://api.example.com", AccessToken: "tok-2"}
	if err := SaveCredentials(path, creds); err != nil {
		t.Fatalf("SaveCredentials: %v", err)
	}
	body, _ := os.ReadFile(path)
	if !strings.Contains(string(body), "tok-2") {
		t.Fatalf("fallback file missing tokens: %s", body)
	}
	got, err := LoadCredentials(path)
	if err != nil {
		t.Fatalf("LoadCredentials: %v", err)
	}
	if got.AccessToken != "tok-2" {
		t.Fatalf("creds = %+v", got)
	}
}

func TestRemoveCredentialsClearsBoth(t *testing.T) {
	store := map[string]string{}
	b := fakeBackend(t, store)
	origKeychain := keychainForTest
	keychainForTest = func() *keychainBackend { return b }
	t.Cleanup(func() { keychainForTest = origKeychain })

	dir := t.TempDir()
	path := filepath.Join(dir, ".solti", "credentials.json")
	if err := SaveCredentials(path, Credentials{APIURL: "https://api.example.com", AccessToken: "tok-3"}); err != nil {
		t.Fatal(err)
	}
	if err := RemoveCredentials(path); err != nil {
		t.Fatalf("RemoveCredentials: %v", err)
	}
	if _, ok := store["https://api.example.com"]; ok {
		t.Fatal("keychain entry survived removal")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("file survived removal")
	}
}

func TestKeychainAccountDerived(t *testing.T) {
	if KeychainAccount("https://api.example.com/") != "https://api.example.com" {
		t.Fatal("trailing slash must be trimmed (one account per deployment)")
	}
}
