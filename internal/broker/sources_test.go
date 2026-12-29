package broker

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestVaultSourceKVv2(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Vault-Token") != "vault-root-token" {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		if r.URL.Path != "/v1/secret/data/solti/db-pass" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"data":     map[string]any{"value": "pg-pass"},
				"metadata": map[string]any{"version": 3},
			},
		})
	}))
	defer srv.Close()
	src := &VaultSource{Addr: srv.URL, TokenEnv: "TEST_VAULT_TOKEN", PathPrefix: "secret/data/solti", Getenv: func(k string) string { return "vault-root-token" }}
	value, version, err := src.Get(context.Background(), "db-pass")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if string(value) != "pg-pass" || version != "3" {
		t.Fatalf("value=%q version=%q", value, version)
	}
}

func TestVaultSourceKVv1Fallback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"value": "kv1-secret"}})
	}))
	defer srv.Close()
	src := &VaultSource{Addr: srv.URL, TokenEnv: "T", PathPrefix: "secret", Getenv: func(string) string { return "t" }}
	value, _, err := src.Get(context.Background(), "x")
	if err != nil || string(value) != "kv1-secret" {
		t.Fatalf("value=%q err=%v", value, err)
	}
}

func TestVaultSourceMissing(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer srv.Close()
	src := &VaultSource{Addr: srv.URL, TokenEnv: "T", PathPrefix: "p", Getenv: func(string) string { return "t" }}
	if _, _, err := src.Get(context.Background(), "gone"); err != ErrMissingSecret {
		t.Fatalf("err = %v, want ErrMissingSecret", err)
	}
}

func TestAWSSMSourceOverHTTP(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Amz-Target") != "secretsmanager.GetSecretValue" {
			http.Error(w, "bad target", http.StatusBadRequest)
			return
		}
		if r.Header.Get("Authorization") == "" || r.Header.Get("X-Amz-Date") == "" {
			http.Error(w, "unsigned", http.StatusForbidden)
			return
		}
		var body struct {
			SecretID string `json:"SecretId"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.SecretID == "gone" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"__type":"ResourceNotFoundException"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"SecretString": "sm-value", "VersionId": "v-9"})
	}))
	defer srv.Close()

	getenv := func(k string) string {
		if k == "AWS_ACCESS_KEY_ID" {
			return "AKIDEXAMPLE"
		}
		if k == "AWS_SECRET_ACCESS_KEY" {
			return "host-secret"
		}
		return ""
	}
	// The host-credential env contract feeds the source.
	if awsHostCredentialsFromEnv(getenv, "us-east-1").SecretAccessKey == "" {
		t.Fatal("host credential env contract broken")
	}
	src := &AWSSMSource{Region: "us-east-1", Endpoint: srv.URL, Host: func() AWSHostCredentials {
		return awsHostCredentialsFromEnv(getenv, "us-east-1")
	}, Now: func() time.Time { return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC) }}
	value, version, err := src.Get(context.Background(), "prod-key")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if string(value) != "sm-value" || version != "v-9" {
		t.Fatalf("value=%q version=%q", value, version)
	}
	if _, _, err := src.Get(context.Background(), "gone"); err != ErrMissingSecret {
		t.Fatalf("missing err = %v", err)
	}
}

func TestGCPSMSourceOverHTTP(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer gcp-tok" {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		if !strings.HasSuffix(r.URL.Path, "/projects/p1/secrets/api-key/versions/latest:access") {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"name":    "projects/p1/secrets/api-key/versions/7",
			"payload": map[string]any{"data": base64Encode([]byte("gcp-value"))},
		})
	}))
	defer srv.Close()
	src := &GCPSMSource{Project: "p1", Endpoint: srv.URL, Token: "gcp-tok"}
	value, version, err := src.Get(context.Background(), "api-key")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if string(value) != "gcp-value" || version != "7" {
		t.Fatalf("value=%q version=%q", value, version)
	}
}

func TestAzureKVSourceOverHTTP(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("api-version") != "7.4" {
			http.Error(w, "api version", http.StatusBadRequest)
			return
		}
		if r.Header.Get("Authorization") != "Bearer az-tok" {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"value":      "az-value",
			"attributes": map[string]any{"updated": 1767225600},
		})
	}))
	defer srv.Close()
	src := &AzureKVSource{VaultURL: srv.URL, Token: "az-tok"}
	value, version, err := src.Get(context.Background(), "db-pass")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if string(value) != "az-value" || version != "1767225600" {
		t.Fatalf("value=%q version=%q", value, version)
	}
}

func TestAzureKVSourceRequiresToken(t *testing.T) {
	src := &AzureKVSource{VaultURL: "https://v.example", TokenEnv: "NOPE_UNSET"}
	if _, _, err := src.Get(context.Background(), "x"); err == nil {
		t.Fatal("azure source without a token must fail closed")
	}
}
