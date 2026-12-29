// §7.3 outbound-only callbacks (POST /internal/vm/{start,heartbeat,
// logs,finish}) + the W11 artifact presign channel
// (POST /internal/vm/artifact). Auth = the bundle's session-scoped
// callback token. Everything is outbound HTTPS; no inbound ports.

package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

// Callbacks posts the §7.3 callbacks against the API.
type Callbacks struct {
	APIURL string // e.g. https://api.internal.example (SOLTI_API_URL, §7.2 payload)
	Token  string // bundle callback_token
	Client *http.Client
	Log    *slog.Logger
}

// NewCallbacks builds the callback client (15s per-request bound).
func NewCallbacks(apiURL, token string, log *slog.Logger) *Callbacks {
	return &Callbacks{
		APIURL: strings.TrimRight(apiURL, "/"),
		Token:  token,
		Client: &http.Client{Timeout: 15 * time.Second},
		Log:    log,
	}
}

// post sends one callback body (JSON) to path; 2xx → nil.
func (c *Callbacks) post(ctx context.Context, path string, body any) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.APIURL+path, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.Client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		probe, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
		return fmt.Errorf("harness: %s → HTTP %d: %s", path, resp.StatusCode, strings.TrimSpace(string(probe)))
	}
	return nil
}

// Start fires POST /internal/vm/start (§7.1 booting → running).
func (c *Callbacks) Start(ctx context.Context, viewers int) error {
	return c.post(ctx, "/internal/vm/start", map[string]any{"viewers": viewers})
}

// Heartbeat fires POST /internal/vm/heartbeat (liveness + viewer
// presence + turn_running, §7.3 → §8 idle-kill).
func (c *Callbacks) Heartbeat(ctx context.Context, viewers int, turnRunning bool) error {
	return c.post(ctx, "/internal/vm/heartbeat", map[string]any{"viewers": viewers, "turn_running": turnRunning})
}

// Metrics posts one §7.3 metrics payload to /internal/vm/metrics. W12
// (§9.4): the run loop posts the cumulative §7.5 usage snapshot on each
// turn boundary — the API persists it onto agent_sessions.usage for the
// scheduler's turn-boundary budget enforcement.
func (c *Callbacks) Metrics(ctx context.Context, payload any) error {
	return c.post(ctx, "/internal/vm/metrics", map[string]any{"payload": payload})
}

// Logs fires POST /internal/vm/logs (batched stderr/harness lines).
func (c *Callbacks) Logs(ctx context.Context, lines []string) error {
	if len(lines) == 0 {
		return nil
	}
	return c.post(ctx, "/internal/vm/logs", map[string]any{"lines": lines})
}

// Finish fires POST /internal/vm/finish with retries (the terminal
// transition matters: state = tearing_down, scheduler completes teardown).
func (c *Callbacks) Finish(ctx context.Context, exitState, errText string) error {
	body := map[string]any{"exit_state": exitState}
	if errText != "" {
		body["error"] = errText
	}
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if err := c.post(ctx, "/internal/vm/finish", body); err == nil {
			return nil
		} else {
			lastErr = err
			select {
			case <-ctx.Done():
				return lastErr
			case <-time.After(time.Duration(attempt+1) * time.Second):
			}
		}
	}
	return lastErr
}

// ArtifactURL mints one presigned artifact PUT (§7.5): returns the PUT
// URL and the object ref recorded in chat.jsonl blocks.
func (c *Callbacks) ArtifactURL(ctx context.Context, name, mime string) (putURL, ref string, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.APIURL+"/internal/vm/artifact",
		bytes.NewReader(mustJSON(map[string]string{"name": name, "mime": mime})))
	if err != nil {
		return "", "", err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.Client.Do(req)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		probe, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
		return "", "", fmt.Errorf("harness: artifact presign → HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(probe)))
	}
	var out struct {
		PutURL string `json:"put_url"`
		Ref    string `json:"ref"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil {
		return "", "", err
	}
	return out.PutURL, out.Ref, nil
}

// PutObject uploads bytes to a presigned URL (workspace tgz, chat.jsonl,
// §7.5 artifacts — one channel, one helper).
func (c *Callbacks) PutObject(ctx context.Context, putURL string, body []byte, contentType string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, putURL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	client := &http.Client{Timeout: 5 * time.Minute}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		probe, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
		return fmt.Errorf("harness: presigned PUT → HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(probe)))
	}
	return nil
}

// GetObject fetches bytes from a presigned URL (workspace restore).
// NotFound → empty body + nil error.
func GetObject(ctx context.Context, getURL string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, getURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := (&http.Client{Timeout: 5 * time.Minute}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusForbidden {
		// No prior workspace (fresh session) or an expired/absent object.
		return nil, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, fmt.Errorf("harness: presigned GET → HTTP %d", resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 1<<30))
}

// mustJSON marshals or panics — argument shapes here are literal maps.
func mustJSON(v any) []byte {
	raw, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return raw
}
