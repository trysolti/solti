// OS keychain secret storage for the solti CLI credentials (solti-oss
// spec §4: "credentials in the OS keychain"). Backends:
//
//   - macOS: `security` (Keychain Services generic passwords),
//   - Linux: `secret-tool` (libsecret / Secret Service D-Bus),
//   - other platforms (or a missing backend binary): the documented
//     fallback is the 0600 credentials file (~/.solti/credentials.json).
//
// The service name is "solti-cli"; the account is the API base URL, so
// credentials for multiple deployments coexist. Binary paths are
// injectable for tests (the keychainBackend seam); production resolves
// via PATH.
package solticli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// KeychainService is the generic-password service name.
const KeychainService = "solti-cli"

// keychainBackend is the test seam: one exec wrapper per backend binary.
type keychainBackend struct {
	name string
	// run executes the backend with args + stdin, returning combined
	// stdout (and non-zero exit as an error).
	run func(args []string, stdin string) (string, error)
	// available reports whether the binary exists.
	available func() bool
}

// pathLooker resolves a binary on PATH.
func pathLooker(bin string) func() bool {
	return func() bool {
		_, err := exec.LookPath(bin)
		return err == nil
	}
}

// securityBackend is the macOS Keychain backend.
func securityBackend() *keychainBackend {
	return &keychainBackend{
		name: "security",
		run: func(args []string, stdin string) (string, error) {
			cmd := exec.Command("security", args...)
			if stdin != "" {
				cmd.Stdin = strings.NewReader(stdin)
			}
			var out bytes.Buffer
			cmd.Stdout = &out
			cmd.Stderr = &out
			err := cmd.Run()
			text := strings.TrimRight(out.String(), "\n")
			if err != nil {
				return text, err
			}
			return text, nil
		},
		available: pathLooker("security"),
	}
}

// secretToolBackend is the Linux Secret Service backend (libsecret).
func secretToolBackend() *keychainBackend {
	return &keychainBackend{
		name: "secret-tool",
		run: func(args []string, stdin string) (string, error) {
			cmd := exec.Command("secret-tool", args...)
			if stdin != "" {
				cmd.Stdin = strings.NewReader(stdin)
			}
			var out bytes.Buffer
			cmd.Stdout = &out
			cmd.Stderr = &out
			err := cmd.Run()
			text := strings.TrimRight(out.String(), "\n")
			if err != nil {
				return text, err
			}
			return text, nil
		},
		available: pathLooker("secret-tool"),
	}
}

// keychainForTest overrides the platform backend resolution (nil = no
// backend); nil itself means "unset, resolve the real platform".
var keychainForTest func() *keychainBackend

// keychain returns the platform backend or nil (no keychain available —
// callers fall back to the 0600 file).
func keychain() *keychainBackend {
	if keychainForTest != nil {
		return keychainForTest()
	}
	if b := securityBackend(); b.available() {
		return b
	}
	if b := secretToolBackend(); b.available() {
		return b
	}
	return nil
}

// KeychainAccount derives the keychain account for an API URL.
func KeychainAccount(apiURL string) string {
	return strings.TrimRight(apiURL, "/")
}

// keychainStore stores secret under service/account (upsert).
func keychainStore(b *keychainBackend, account, secret string) error {
	switch b.name {
	case "security":
		// security add-generic-password -a <account> -s <service> -w <secret> -U
		_, err := b.run([]string{"add-generic-password", "-a", account, "-s", KeychainService, "-w", secret, "-U"}, "")
		return err
	case "secret-tool":
		// secret-tool store --label=solti-cli service solti-cli account <account>
		// (secret read from stdin)
		_, err := b.run([]string{"store", "--label=" + KeychainService, "service", KeychainService, "account", account}, secret)
		return err
	default:
		return fmt.Errorf("keychain: unknown backend %q", b.name)
	}
}

// keychainLoad reads secret under service/account; not found → "".
func keychainLoad(b *keychainBackend, account string) (string, error) {
	switch b.name {
	case "security":
		out, err := b.run([]string{"find-generic-password", "-a", account, "-s", KeychainService, "-w"}, "")
		if err != nil {
			if strings.Contains(out, "could not be found") || strings.Contains(out, "SecKeychainSearch") {
				return "", nil // not stored yet
			}
			return "", err
		}
		return out, nil
	case "secret-tool":
		out, err := b.run([]string{"lookup", "service", KeychainService, "account", account}, "")
		if err != nil {
			return "", nil // lookup exits non-zero when absent
		}
		return out, nil
	default:
		return "", fmt.Errorf("keychain: unknown backend %q", b.name)
	}
}

// keychainDelete removes the entry under service/account.
func keychainDelete(b *keychainBackend, account string) error {
	switch b.name {
	case "security":
		_, err := b.run([]string{"delete-generic-password", "-a", account, "-s", KeychainService}, "")
		if err != nil && strings.Contains(err.Error(), "could not be found") {
			return nil
		}
		return err
	case "secret-tool":
		_, err := b.run([]string{"clear", "service", KeychainService, "account", account}, "")
		return err // absent entries clear successfully
	default:
		return fmt.Errorf("keychain: unknown backend %q", b.name)
	}
}

// SaveCredentials persists the credential set: OS keychain first, the
// 0600 file as the fallback (and always as the file-based fallback for
// tooling that reads it). When the keychain holds the secret, the file
// carries a pointer WITHOUT the tokens (so a leaked file is not a
// credential leak).
func SaveCredentials(path string, creds Credentials) error {
	if b := keychain(); b != nil && creds.APIURL != "" {
		body, err := json.MarshalIndent(creds, "", "  ")
		if err != nil {
			return fmt.Errorf("solti login: marshal credentials: %w", err)
		}
		if err := keychainStore(b, KeychainAccount(creds.APIURL), string(body)); err != nil {
			// Keychain refused (locked, no TTY grant): fall back to the
			// file rather than losing the login.
			fmt.Fprintf(os.Stderr, "solti login: keychain unavailable (%v); storing in %s (0600)\n", err, path)
			return saveCredentialsFile(path, creds)
		}
		_ = os.Remove(path) // migrate out of any legacy file
		return saveCredentialsFile(path, Credentials{APIURL: creds.APIURL, Keychain: true})
	}
	return saveCredentialsFile(path, creds)
}

// LoadCredentials reads the credential set: keychain first, file
// fallback (both the full legacy file and the keychain-pointer file).
func LoadCredentials(path string) (Credentials, error) {
	if body, err := os.ReadFile(path); err == nil {
		var creds Credentials
		if err := json.Unmarshal(body, &creds); err == nil && creds.Keychain && creds.APIURL != "" {
			if b := keychain(); b != nil {
				secret, err := keychainLoad(b, KeychainAccount(creds.APIURL))
				if err == nil && secret != "" {
					var full Credentials
					if err := json.Unmarshal([]byte(secret), &full); err == nil {
						return full, nil
					}
				}
			}
			return creds, nil // pointer without tokens (keychain empty)
		}
		if err == nil && creds.AccessToken != "" {
			return creds, nil // legacy full file
		}
	}
	if b := keychain(); b != nil {
		// No file pointer: try the default account (single-deployment
		// logins) — needs the API URL, which only the file knows, so
		// this only resolves for the SOLTI_API_URL default.
		if api := os.Getenv("SOLTI_API_URL"); api != "" {
			secret, err := keychainLoad(b, KeychainAccount(api))
			if err == nil && secret != "" {
				var full Credentials
				if err := json.Unmarshal([]byte(secret), &full); err == nil {
					return full, nil
				}
			}
		}
	}
	return Credentials{}, ErrNoCredentials
}

// ErrNoCredentials marks "not logged in".
var ErrNoCredentials = fmt.Errorf("solti: not logged in (run `solti login`)")

// RemoveCredentials deletes the keychain entry + the file.
func RemoveCredentials(path string) error {
	if body, err := os.ReadFile(path); err == nil {
		var creds Credentials
		if json.Unmarshal(body, &creds) == nil && creds.APIURL != "" {
			if b := keychain(); b != nil {
				_ = keychainDelete(b, KeychainAccount(creds.APIURL))
			}
		}
	}
	return os.Remove(path)
}

// saveCredentialsFile writes the file at 0600 (the legacy store).
func saveCredentialsFile(path string, creds Credentials) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("solti login: create config dir: %w", err)
	}
	body, err := json.MarshalIndent(creds, "", "  ")
	if err != nil {
		return fmt.Errorf("solti login: marshal credentials: %w", err)
	}
	if err := os.WriteFile(path, body, 0o600); err != nil {
		return fmt.Errorf("solti login: write credentials: %w", err)
	}
	return nil
}
