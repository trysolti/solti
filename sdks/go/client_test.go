package solti

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestNewValidatesBaseURL(t *testing.T) {
	if _, err := New("://bad"); err == nil {
		t.Fatal("New(://bad) succeeded, want error")
	}
	c, err := New("http://api.example.com/")
	if err != nil {
		t.Fatalf("New error = %v", err)
	}
	if c.BaseURL != "http://api.example.com" {
		t.Fatalf("BaseURL = %q, trailing slash must be trimmed", c.BaseURL)
	}
}

func TestPing(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}))
	defer ts.Close()
	c, err := New(ts.URL)
	if err != nil {
		t.Fatalf("New error = %v", err)
	}
	if err := c.Ping(context.Background()); err != nil {
		t.Fatalf("Ping error = %v", err)
	}
}

func TestPingNonOK(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer ts.Close()
	c, _ := New(ts.URL)
	if err := c.Ping(context.Background()); err == nil {
		t.Fatal("Ping on 503 succeeded, want error")
	}
}

func TestDoSendsAuthAndDecodesJSON(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer sk_test" {
			t.Errorf("Authorization = %q, want Bearer sk_test", got)
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"ok": "yes"})
	}))
	defer ts.Close()
	c, _ := New(ts.URL)
	var out map[string]string
	if err := c.WithToken("sk_test").do(context.Background(), http.MethodGet, "/x", nil, &out); err != nil {
		t.Fatalf("do error = %v", err)
	}
	if out["ok"] != "yes" {
		t.Fatalf("decoded = %v", out)
	}
}
