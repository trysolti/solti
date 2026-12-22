// API client for the solti CLI commands (solti-oss spec §6.2 §9.3 REST
// surface). Bearer access-token auth from the credential store; org and
// project resolve from /v1/me/summary (the §5.3 1-org/1-project model;
// flags override for multi-project accounts).
package solticli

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

// Client talks to solti-api with the stored credentials.
type Client struct {
	APIURL string
	Token  string
	// HTTPClient overrides the client (tests); nil = 30s default.
	HTTPClient *http.Client
}

// NewClient builds a client from the stored credentials.
func NewClient(creds Credentials) *Client {
	return &Client{APIURL: creds.APIURL, Token: creds.AccessToken}
}

// apiError carries the endpoint's error payload for command output.
type apiError struct {
	Status  int
	Method  string
	Path    string
	Message string
}

func (e *apiError) Error() string {
	return fmt.Sprintf("%s %s: HTTP %d: %s", e.Method, e.Path, e.Status, e.Message)
}

// do runs one authenticated JSON API call and decodes the response into
// out (nil skips decoding).
func (c *Client) do(ctx context.Context, method, path string, body, out any) error {
	u := strings.TrimRight(c.APIURL, "/") + path
	var reader io.Reader
	if body != nil {
		buf, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("encode request: %w", err)
		}
		reader = bytes.NewReader(buf)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, reader)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	client := c.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := strings.TrimSpace(string(raw))
		var doc struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(raw, &doc) == nil && doc.Error != "" {
			msg = doc.Error
		}
		if len(msg) > 512 {
			msg = msg[:512]
		}
		return &apiError{Status: resp.StatusCode, Method: method, Path: path, Message: msg}
	}
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("decode %s %s response: %w", method, path, err)
		}
	}
	return nil
}

// Summary mirrors /v1/me/summary (§5.3).
type Summary struct {
	User struct {
		ID    string `json:"id"`
		Email string `json:"email"`
	} `json:"user"`
	Orgs []struct {
		ID       string `json:"id"`
		Slug     string `json:"slug"`
		Name     string `json:"name"`
		Projects []struct {
			ID   string `json:"id"`
			Slug string `json:"slug"`
			Name string `json:"name"`
		} `json:"projects"`
	} `json:"orgs"`
}

// MeSummary fetches the caller's org/project summary.
func (c *Client) MeSummary(ctx context.Context) (*Summary, error) {
	var s Summary
	if err := c.do(ctx, http.MethodGet, "/v1/me/summary", nil, &s); err != nil {
		return nil, err
	}
	return &s, nil
}

// ResolveScope picks the org/project the cron commands act on: the
// explicit flags when given, else the first org/project (the §5.3
// 1-org/1-project deployment shape).
func (c *Client) ResolveScope(ctx context.Context, orgID, projectID string) (string, string, error) {
	s, err := c.MeSummary(ctx)
	if err != nil {
		return "", "", err
	}
	if orgID != "" && projectID != "" {
		return orgID, projectID, nil
	}
	if len(s.Orgs) == 0 {
		return "", "", fmt.Errorf("no organizations on this account")
	}
	org := s.Orgs[0]
	if orgID != "" {
		for _, o := range s.Orgs {
			if o.ID == orgID || o.Slug == orgID {
				org = o
				break
			}
		}
	}
	if projectID == "" {
		if len(org.Projects) == 0 {
			return "", "", fmt.Errorf("org %s has no projects", org.Name)
		}
		projectID = org.Projects[0].ID
	}
	return org.ID, projectID, nil
}

// CronSession mirrors the §9.3 definition shape (cronSessionJSON).
type CronSession struct {
	ID                string          `json:"id"`
	ProjectID         string          `json:"project_id"`
	Name              string          `json:"name"`
	ScheduleCron      string          `json:"schedule_cron"`
	ScheduleTZ        string          `json:"schedule_tz"`
	ConcurrencyPolicy string          `json:"concurrency_policy"`
	WorkspaceMode     string          `json:"workspace_mode"`
	WebhookURL        string          `json:"webhook_url,omitempty"`
	Enabled           bool            `json:"enabled"`
	NextRunAt         time.Time       `json:"next_run_at"`
	LastRunAt         *time.Time      `json:"last_run_at,omitempty"`
	SkippedCount      int             `json:"skipped_count"`
	CreatedAt         time.Time       `json:"created_at"`
	Template          json.RawMessage `json:"template,omitempty"`
}

// CronRun mirrors the run shape (cronRunJSON).
type CronRun struct {
	ID                string     `json:"id"`
	CronSessionID     string     `json:"cron_session_id"`
	AgentSessionID    string     `json:"agent_session_id,omitempty"`
	Trigger           string     `json:"trigger"`
	State             string     `json:"state"`
	AgentSessionState string     `json:"agent_session_state,omitempty"`
	StartedAt         *time.Time `json:"started_at,omitempty"`
	FinishedAt        *time.Time `json:"finished_at,omitempty"`
	CreatedAt         time.Time  `json:"created_at"`
}

// CronCreateRequest is the §9.3 create body (from the CLI flags).
type CronCreateRequest struct {
	Name              string               `json:"name"`
	ScheduleCron      string               `json:"schedule_cron"`
	ScheduleTZ        string               `json:"schedule_tz,omitempty"`
	Template          AgentSessionTemplate `json:"template"`
	ConcurrencyPolicy string               `json:"concurrency_policy,omitempty"`
	WorkspaceMode     string               `json:"workspace_mode,omitempty"`
	WebhookURL        string               `json:"webhook_url,omitempty"`
}

// AgentSessionTemplate mirrors the §6.2/§9.3 template block the CLI
// supports (prompt + optional image/env/timeout; vm shape hints stay
// API-side for now).
type AgentSessionTemplate struct {
	Prompt         string            `json:"prompt"`
	Image          string            `json:"image,omitempty"`
	Env            map[string]string `json:"env,omitempty"`
	TimeoutSeconds int               `json:"timeout_seconds,omitempty"`
}

func (c *Client) cronPath(org, proj string) string {
	return "/v1/orgs/" + url.PathEscape(org) + "/projects/" + url.PathEscape(proj) + "/cron-agent-sessions"
}

// CronCreate creates a cron agent session definition (§9.3). The
// webhook secret is returned exactly once at creation.
func (c *Client) CronCreate(ctx context.Context, org, proj string, req CronCreateRequest) (*CronSession, string, error) {
	var resp struct {
		CronSession
		WebhookSecret string `json:"webhook_secret,omitempty"`
	}
	if err := c.do(ctx, http.MethodPost, c.cronPath(org, proj), req, &resp); err != nil {
		return nil, "", err
	}
	s := resp.CronSession
	return &s, resp.WebhookSecret, nil
}

// CronList lists the project's cron definitions.
func (c *Client) CronList(ctx context.Context, org, proj string) ([]CronSession, error) {
	var out []CronSession
	if err := c.do(ctx, http.MethodGet, c.cronPath(org, proj), nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// CronGet fetches one definition.
func (c *Client) CronGet(ctx context.Context, org, proj, id string) (*CronSession, error) {
	var out CronSession
	if err := c.do(ctx, http.MethodGet, c.cronPath(org, proj)+"/"+url.PathEscape(id), nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// CronPatch PATCHes enabled/policy fields (pause = enabled:false,
// resume = enabled:true; the full §9.3 PATCH surface stays API-side).
func (c *Client) CronSetEnabled(ctx context.Context, org, proj, id string, enabled bool) (*CronSession, error) {
	var out CronSession
	body := map[string]any{"enabled": enabled}
	if err := c.do(ctx, http.MethodPatch, c.cronPath(org, proj)+"/"+url.PathEscape(id), body, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// CronDelete deletes (disable + cancel active runs) a definition.
func (c *Client) CronDelete(ctx context.Context, org, proj, id string) error {
	return c.do(ctx, http.MethodDelete, c.cronPath(org, proj)+"/"+url.PathEscape(id), nil, nil)
}

// CronTrigger manually triggers a run (§9.1 policies apply).
func (c *Client) CronTrigger(ctx context.Context, org, proj, id string) (*CronRun, error) {
	var out CronRun
	if err := c.do(ctx, http.MethodPost, c.cronPath(org, proj)+"/"+url.PathEscape(id)+"/trigger", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// CronRuns lists a definition's runs (newest 100).
func (c *Client) CronRuns(ctx context.Context, org, proj, id string) ([]CronRun, error) {
	var out []CronRun
	if err := c.do(ctx, http.MethodGet, c.cronPath(org, proj)+"/"+url.PathEscape(id)+"/runs", nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}
