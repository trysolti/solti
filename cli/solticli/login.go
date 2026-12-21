// Package solticli implements the solti CLI client library: the PKCE
// loopback login flow against solti-api (solti-oss spec §4) and the
// credential file store. `solti bake-image` and session/cron management
// arrive with W3/W5; this package carries the login contract now.
//
// The PKCE primitives come from internal/pkce — the shared RFC 7636
// implementation used by both solti-api (server side) and this CLI
// (client side), one definition per concept.
package solticli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/solti-oss/solti/internal/pkce"
)

// CallbackPath is the fixed loopback callback path.
const CallbackPath = "/callback"

// LoginFlow runs the CLI side of the PKCE loopback flow.
type LoginFlow struct {
	// APIURL is the solti-api base URL.
	APIURL string
	// OpenBrowser opens the authorization URL (injectable for tests).
	OpenBrowser func(authorizeURL string) error
	// Timeout bounds the whole flow (default 5 minutes).
	Timeout time.Duration
}

// LoginResult is the outcome of a successful login.
type LoginResult struct {
	AccessToken  string
	RefreshToken string
	ExpiresAt    time.Time
}

// callbackWaiter owns the loopback listener for one login attempt.
type callbackWaiter struct {
	listener net.Listener
	server   *http.Server
	result   chan callbackResult
}

type callbackResult struct {
	code  string
	state string
	err   error
}

// Run executes the flow:
//  1. listen on 127.0.0.1:<random free port>
//  2. open the browser at {APIURL}/auth/cli/start?code_challenge&state&redirect_uri
//  3. wait for the loopback callback (?code&state), validating state
//  4. POST {APIURL}/auth/cli/token {code, code_verifier}
func (f *LoginFlow) Run(ctx context.Context) (*LoginResult, error) {
	if f.APIURL == "" {
		return nil, errors.New("solti login: --api-url (or SOLTI_API_URL) is required")
	}
	timeout := f.Timeout
	if timeout == 0 {
		timeout = 5 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	verifier, err := pkce.NewCodeVerifier()
	if err != nil {
		return nil, fmt.Errorf("solti login: %w", err)
	}
	state, err := pkce.NewState()
	if err != nil {
		return nil, fmt.Errorf("solti login: %w", err)
	}

	waiter, err := newCallbackWaiter()
	if err != nil {
		return nil, fmt.Errorf("solti login: loopback listener: %w", err)
	}
	defer waiter.close()

	redirectURI := fmt.Sprintf("http://127.0.0.1:%d%s", waiter.port(), CallbackPath)
	startURL := fmt.Sprintf("%s/auth/cli/start?code_challenge=%s&state=%s&redirect_uri=%s",
		strings.TrimRight(f.APIURL, "/"),
		url.QueryEscape(pkce.CodeChallengeS256(verifier)),
		url.QueryEscape(state),
		url.QueryEscape(redirectURI),
	)
	open := f.OpenBrowser
	if open == nil {
		open = defaultOpenBrowser
	}
	if err := open(startURL); err != nil {
		fmt.Fprintf(os.Stderr, "solti login: open this URL in your browser:\n  %s\n", startURL)
	}

	cb, err := waiter.wait(ctx)
	if err != nil {
		return nil, fmt.Errorf("solti login: %w", err)
	}
	if cb.state != state {
		return nil, errors.New("solti login: state mismatch (possible CSRF); aborting")
	}

	res, err := f.exchange(ctx, cb.code, verifier)
	if err != nil {
		return nil, err
	}
	return res, nil
}

func (f *LoginFlow) exchange(ctx context.Context, code, verifier string) (*LoginResult, error) {
	body, _ := json.Marshal(map[string]string{"code": code, "code_verifier": verifier})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimRight(f.APIURL, "/")+"/auth/cli/token", strings.NewReader(string(body)))
	if err != nil {
		return nil, fmt.Errorf("solti login: token exchange request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("solti login: token exchange: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("solti login: token exchange failed with status %d", resp.StatusCode)
	}
	var out struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresAt    string `json:"expires_at"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("solti login: decode token response: %w", err)
	}
	res := &LoginResult{AccessToken: out.AccessToken, RefreshToken: out.RefreshToken}
	if out.ExpiresAt != "" {
		if t, err := time.Parse(time.RFC3339, out.ExpiresAt); err == nil {
			res.ExpiresAt = t
		}
	}
	return res, nil
}

func newCallbackWaiter() (*callbackWaiter, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	w := &callbackWaiter{listener: listener, result: make(chan callbackResult, 1)}
	mux := http.NewServeMux()
	mux.HandleFunc(CallbackPath, func(rw http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if errStr := q.Get("error"); errStr != "" {
			w.result <- callbackResult{err: fmt.Errorf("authorization failed: %s", errStr)}
			fmt.Fprintln(rw, "Login failed — see the CLI output.")
			return
		}
		w.result <- callbackResult{code: q.Get("code"), state: q.Get("state")}
		fmt.Fprintln(rw, "Login complete — you can close this tab.")
	})
	w.server = &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = w.server.Serve(listener) }()
	return w, nil
}

func (w *callbackWaiter) port() int {
	return w.listener.Addr().(*net.TCPAddr).Port
}

func (w *callbackWaiter) wait(ctx context.Context) (callbackResult, error) {
	select {
	case res := <-w.result:
		if res.err != nil {
			return callbackResult{}, res.err
		}
		if res.code == "" {
			return callbackResult{}, errors.New("solti login: callback missing code")
		}
		return res, nil
	case <-ctx.Done():
		return callbackResult{}, fmt.Errorf("timed out waiting for browser authorization: %w", ctx.Err())
	}
}

func (w *callbackWaiter) close() {
	_ = w.server.Close()
}

// defaultOpenBrowser is the platform opener; failures degrade to the
// printed-URL fallback (Run already handles the error path).
func defaultOpenBrowser(authorizeURL string) error {
	_, err := openBrowserCmd(authorizeURL)
	return err
}

// Credentials is the on-disk credential store (spec: OS keychain; the
// file store with mode 0600 is the W2 default — keychain wiring lands
// with the W3 CLI pass).
type Credentials struct {
	APIURL       string `json:"api_url"`
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresAt    string `json:"expires_at,omitempty"`
}

// CredentialsPath resolves ~/.solti/credentials.json.
func CredentialsPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("solti login: resolve home dir: %w", err)
	}
	return filepath.Join(home, ".solti", "credentials.json"), nil
}

// SaveCredentials writes credentials with mode 0600.
func SaveCredentials(path string, creds Credentials) error {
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
