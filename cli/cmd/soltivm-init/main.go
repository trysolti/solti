// soltivm-init — the worker VM bootstrap binary (solti-oss spec §2, §7.2).
// Runs INSIDE the worker VM: reads the §7.2 payload from the environment
// (SOLTI_API_URL, SOLTI_VM_TOKEN, SOLTI_REGION_HINT — delivered via
// cloud user-data/metadata ONLY, never SSH), performs the ONE-TIME HTTPS
// pull of the bootstrap bundle from the API, and writes it 0600. All
// traffic is outbound; no inbound ports are opened, port 22 is never used.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// bundleOut is the default bundle path; override with SOLTI_BUNDLE_OUT
// or --out.
const bundleOut = "/run/solti/bootstrap-bundle.json"

// pullAttempts × pullBackoff ≈ 5 min of patience (matches the §7.2
// 15-minute token TTL with boot slack).
const (
	pullAttempts = 60
	pullBackoff  = 5 * time.Second
)

func main() {
	out := flag.String("out", envOr("SOLTI_BUNDLE_OUT", bundleOut), "bundle output path")
	apiURL := flag.String("api-url", os.Getenv("SOLTI_API_URL"), "solti-api base URL (§7.2 payload)")
	token := flag.String("token", os.Getenv("SOLTI_VM_TOKEN"), "one-time VM token (§7.2 payload)")
	region := flag.String("region", os.Getenv("SOLTI_REGION_HINT"), "region hint (§7.2 payload)")
	vmID := flag.String("vm-id", envOr("SOLTI_PROVIDER_VM_ID", providerVMID()), "observed provider VM id (metadata server)")
	timeout := flag.Duration("timeout", 6*time.Minute, "overall pull deadline")
	flag.Parse()

	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	slog.SetDefault(logger)

	if *apiURL == "" || *token == "" {
		logger.Error("SOLTI_API_URL and SOLTI_VM_TOKEN are required (§7.2 payload)")
		os.Exit(2)
	}

	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()

	bundle, err := pull(ctx, logger, *apiURL, *token, *region, *vmID)
	if err != nil {
		logger.Error("bootstrap pull failed", "err", err)
		os.Exit(1)
	}
	if err := writeBundle(*out, bundle); err != nil {
		logger.Error("bundle write failed", "err", err)
		os.Exit(1)
	}
	var probe map[string]any
	_ = json.Unmarshal(bundle, &probe)
	keys := make([]string, 0, len(probe))
	for k := range probe {
		keys = append(keys, k)
	}
	// NEVER log the bundle contents (session env/secrets inside); only
	// the shape.
	logger.Info("bootstrap bundle received", "out", *out, "fields", keys)
}

// pull POSTs the one-time token to /internal/vm/bootstrap with retries
// (the API may still be starting when the VM boots).
func pull(ctx context.Context, logger *slog.Logger, apiURL, token, region, vmID string) ([]byte, error) {
	body := map[string]string{"provider_vm_id": vmID, "region": region}
	raw, _ := json.Marshal(body)
	client := &http.Client{Timeout: 15 * time.Second}
	var lastErr error
	for attempt := 1; attempt <= pullAttempts; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(apiURL, "/")+"/internal/vm/bootstrap", bytes.NewReader(raw))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			lastErr = err
		} else {
			switch {
			case resp.StatusCode == http.StatusOK:
				payload, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
				resp.Body.Close()
				if err != nil {
					return nil, fmt.Errorf("read bundle: %w", err)
				}
				return payload, nil
			case resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusConflict:
				resp.Body.Close()
				return nil, fmt.Errorf("bootstrap rejected (HTTP %d); token invalid, expired or identity mismatch", resp.StatusCode)
			default:
				probe, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
				resp.Body.Close()
				lastErr = fmt.Errorf("HTTP %d: %s", resp.StatusCode, probe)
			}
		}
		logger.Warn("bootstrap attempt failed; retrying", "attempt", attempt, "err", lastErr)
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("pull deadline exceeded: %w", lastErr)
		case <-time.After(pullBackoff):
		}
	}
	return nil, fmt.Errorf("pull attempts exhausted: %w", lastErr)
}

// writeBundle stores the bundle 0600 (session secrets inside).
func writeBundle(path string, bundle []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return os.WriteFile(path, bundle, 0o600)
}

// providerVMID resolves the OBSERVED provider VM id from the platform
// metadata server (§7.2 step 3: the API binds the token to this id).
func providerVMID() string {
	if id := gcpVMID(); id != "" {
		return id
	}
	if id := awsVMID(); id != "" {
		return id
	}
	if id := azureVMID(); id != "" {
		return id
	}
	return "unknown"
}

func gcpVMID() string {
	return metadataGet("http://metadata.google.internal/computeMetadata/v1/instance/id",
		map[string]string{"Metadata-Flavor": "Google"})
}

func awsVMID() string {
	tok := metadataPut("http://169.254.169.254/latest/api/token",
		map[string]string{"X-aws-ec2-metadata-token-ttl-seconds": "60"})
	if tok == "" {
		return ""
	}
	return metadataGet("http://169.254.169.254/latest/meta-data/instance-id",
		map[string]string{"X-aws-ec2-metadata-token": tok})
}

func azureVMID() string {
	return metadataGet("http://169.254.169.254/metadata/instance/compute/vmId?api-version=2021-02-01",
		map[string]string{"Metadata": "true"})
}

var metadataClient = &http.Client{Timeout: 2 * time.Second}

func metadataGet(url string, headers map[string]string) string {
	return metadataCall(http.MethodGet, url, headers)
}

func metadataPut(url string, headers map[string]string) string {
	return metadataCall(http.MethodPut, url, headers)
}

func metadataCall(method, url string, headers map[string]string) string {
	req, err := http.NewRequest(method, url, nil)
	if err != nil {
		return ""
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := metadataClient.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 256))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(body))
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
