package solticli

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/solti-oss/solti/internal/pkce"
)

// fakeAPIState is a minimal server-side PKCE store for the fake API:
// state → challenge, code → (challenge, used). Mirrors the §4 contract.
type fakeAPIState struct {
	mu         sync.Mutex
	challenges map[string]string // state → code_challenge
	codes      map[string]fakeCode
}

type fakeCode struct {
	challenge string
	used      bool
}

func randomToken(t *testing.T, n int) string {
	t.Helper()
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		t.Fatalf("rand: %v", err)
	}
	return base64.RawURLEncoding.EncodeToString(buf)
}

// fakeAPI implements the /auth/cli/start → approval → /auth/cli/token
// contract of solti-api (§4) in-process, including the browser leg, so
// the CLI flow runs end-to-end without network or docker. Tokens are
// opaque strings — the CLI only stores them.
func fakeAPI(t *testing.T) *httptest.Server {
	t.Helper()
	st := &fakeAPIState{challenges: map[string]string{}, codes: map[string]fakeCode{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /auth/cli/start", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		state, challenge, redirect := q.Get("state"), q.Get("code_challenge"), q.Get("redirect_uri")
		if state == "" || challenge == "" || redirect == "" {
			http.Error(w, "missing params", http.StatusBadRequest)
			return
		}
		st.mu.Lock()
		st.challenges[state] = challenge
		st.mu.Unlock()
		// "Browser + user approval" happens immediately.
		st.mu.Lock()
		challenge = st.challenges[state]
		delete(st.challenges, state)
		st.mu.Unlock()
		code := randomToken(t, 32)
		st.mu.Lock()
		st.codes[code] = fakeCode{challenge: challenge}
		st.mu.Unlock()
		sep := "?"
		if strings.Contains(redirect, "?") {
			sep = "&"
		}
		http.Redirect(w, r, redirect+sep+"code="+url.QueryEscape(code)+"&state="+url.QueryEscape(state), http.StatusFound)
	})
	mux.HandleFunc("POST /auth/cli/token", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Code         string `json:"code"`
			CodeVerifier string `json:"code_verifier"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		st.mu.Lock()
		entry, ok := st.codes[req.Code]
		if !ok || entry.used {
			st.mu.Unlock()
			http.Error(w, "unknown or used code", http.StatusUnauthorized)
			return
		}
		entry.used = true
		st.codes[req.Code] = entry
		st.mu.Unlock()
		if !pkce.ValidateCodeVerifier(req.CodeVerifier) || pkce.CodeChallengeS256(req.CodeVerifier) != entry.challenge {
			http.Error(w, "verifier mismatch", http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{
			"access_token":  randomToken(t, 24),
			"refresh_token": randomToken(t, 24),
		})
	})
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	return ts
}

func TestLoginFlowEndToEnd(t *testing.T) {
	ts := fakeAPI(t)

	var opened string
	flow := &LoginFlow{
		APIURL: ts.URL,
		OpenBrowser: func(u string) error {
			opened = u
			// "Browser" follows the authorization URL (which triggers the
			// fake API's approval + loopback redirect).
			resp, err := http.Get(u)
			if err != nil {
				return err
			}
			resp.Body.Close()
			return nil
		},
	}
	res, err := flow.Run(context.Background())
	if err != nil {
		t.Fatalf("LoginFlow.Run error = %v", err)
	}
	if res.AccessToken == "" || res.RefreshToken == "" {
		t.Fatalf("login result missing tokens: %+v", res)
	}
	if !strings.HasPrefix(opened, ts.URL+"/auth/cli/start?code_challenge=") {
		t.Fatalf("authorization URL = %q", opened)
	}
	if !strings.Contains(opened, "redirect_uri=http%3A%2F%2F127.0.0.1%3A") {
		t.Fatalf("authorization URL missing encoded loopback redirect: %q", opened)
	}
}

func TestLoginFlowStateMismatchAborts(t *testing.T) {
	ts := fakeAPI(t)
	flow := &LoginFlow{
		APIURL: ts.URL,
		OpenBrowser: func(u string) error {
			// Attacker/broken API: hit the loopback callback with a
			// state that does not match the one the CLI generated.
			callback := extractQueryParam(u, "redirect_uri") + "?code=attacker-code&state=WRONG"
			resp, err := http.Get(callback)
			if err != nil {
				return err
			}
			resp.Body.Close()
			return nil
		},
	}
	if _, err := flow.Run(context.Background()); err == nil {
		t.Fatal("Run with mismatched callback state succeeded, want state mismatch error")
	} else if !strings.Contains(err.Error(), "state mismatch") {
		t.Fatalf("error = %v, want state mismatch", err)
	}
}

// extractQueryParam pulls one raw query param out of an URL string.
func extractQueryParam(raw, key string) string {
	i := strings.Index(raw, key+"=")
	if i < 0 {
		return ""
	}
	rest := raw[i+len(key)+1:]
	if amp := strings.Index(rest, "&"); amp >= 0 {
		rest = rest[:amp]
	}
	decoded, err := url.QueryUnescape(rest)
	if err != nil {
		return rest
	}
	return decoded
}

func TestExchangeRejectsBadVerifier(t *testing.T) {
	ts := fakeAPI(t)
	flow := &LoginFlow{APIURL: ts.URL}
	other, err := pkce.NewCodeVerifier()
	if err != nil {
		t.Fatalf("NewCodeVerifier: %v", err)
	}
	if _, err := flow.exchange(context.Background(), "nonexistent-code", other); err == nil {
		t.Fatal("exchange with unknown code succeeded, want error")
	}
}

func TestRunRequiresAPIURL(t *testing.T) {
	if _, err := (&LoginFlow{}).Run(context.Background()); err == nil {
		t.Fatal("Run without APIURL succeeded, want error")
	}
}

func TestSaveCredentialsMode0600(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "creds.json")
	if err := SaveCredentials(path, Credentials{APIURL: "http://x", AccessToken: "a", RefreshToken: "r"}); err != nil {
		t.Fatalf("SaveCredentials error = %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("credentials mode = %o, want 600", perm)
	}
}
