// Package solti is the Go client SDK for the Solti Scheduler API
// (solti-oss spec §2). It is versioned and released independently of the
// monorepo core; the W2 skeleton carries the client shell. Full
// endpoint coverage (agent sessions, cron sessions) lands with the SDK
// workstream.
package solti

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Client talks to a solti-api instance. Authentication: either a Bearer
// JWT (user sessions) or an sk_ API key (org/project-scoped machine
// identity) — both sent as `Authorization: Bearer <token>` (spec §4).
type Client struct {
	BaseURL string
	Token   string

	HTTP *http.Client
}

// New creates a client for the API at baseURL (e.g. https://solti.example.com).
func New(baseURL string) (*Client, error) {
	u, err := url.Parse(strings.TrimRight(baseURL, "/"))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("solti: invalid base URL %q", baseURL)
	}
	return &Client{BaseURL: u.String(), HTTP: &http.Client{Timeout: 30 * time.Second}}, nil
}

// WithToken returns a copy of the client authenticated with token.
func (c *Client) WithToken(token string) *Client {
	clone := *c
	clone.Token = token
	return &clone
}

// do performs one authenticated JSON round trip.
func (c *Client) do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return fmt.Errorf("solti: encode request: %w", err)
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, body)
	if err != nil {
		return fmt.Errorf("solti: build request: %w", err)
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("solti: %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		payload, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("solti: %s %s: status %d: %s", method, path, resp.StatusCode, payload)
	}
	if out == nil {
		return nil
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("solti: decode %s %s response: %w", method, path, err)
	}
	return nil
}

// Ping checks /healthz of the configured API.
func (c *Client) Ping(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+"/healthz", nil)
	if err != nil {
		return fmt.Errorf("solti: build request: %w", err)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("solti: healthz: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("solti: healthz: status %d", resp.StatusCode)
	}
	return nil
}
