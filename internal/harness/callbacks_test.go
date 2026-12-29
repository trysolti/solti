package harness

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

// The callback client: artifact presign channel + presigned PUT +
// finish body (§7.3, §7.5) against an httptest fake.
func TestCallbacksArtifactChannel(t *testing.T) {
	var mu sync.Mutex
	artifactBodies := map[string][]byte{}
	var finish map[string]any
	var artifactAuth string
	mux := http.NewServeMux()
	mux.HandleFunc("POST /internal/vm/finish", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer cb-token" {
			t.Errorf("finish missing callback token")
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		finish = body
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("POST /internal/vm/artifact", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		artifactAuth = r.Header.Get("Authorization")
		mu.Unlock()
		// The presigned PUT target is served by the same fake.
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"put_url": "PUT-PLACEHOLDER", // replaced below with the real route
			"ref":     "ws/s/artifacts/img.png",
		})
	})
	mux.HandleFunc("PUT /put/img.png", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		artifactBodies[r.URL.Path] = body
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	})
	// Pre-resolve the PUT URL (the handler above needs the server URL).
	srv := httptest.NewServer(mux)
	defer srv.Close()

	cb := NewCallbacks(srv.URL, "cb-token", slog.New(slog.DiscardHandler))
	cb.Client = srv.Client()

	putURL, ref, err := cb.ArtifactURL(context.Background(), "img.png", "image/png")
	if err != nil {
		t.Fatalf("ArtifactURL: %v", err)
	}
	if ref != "ws/s/artifacts/img.png" {
		t.Fatalf("ref = %q", ref)
	}
	if err := cb.PutObject(context.Background(), srv.URL+"/put/img.png", []byte("PNGDATA"), "image/png"); err != nil {
		t.Fatalf("PutObject: %v", err)
	}
	_ = putURL

	if err := cb.Finish(context.Background(), "failed", "boom"); err != nil {
		t.Fatalf("Finish: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if artifactAuth != "Bearer cb-token" {
		t.Fatalf("artifact auth = %q", artifactAuth)
	}
	if string(artifactBodies["/put/img.png"]) != "PNGDATA" {
		t.Fatalf("artifact body = %q", artifactBodies["/put/img.png"])
	}
	if finish["exit_state"] != "failed" || finish["error"] != "boom" {
		t.Fatalf("finish body = %v", finish)
	}
}

// Presigned GET: 404 (fresh workspace) → empty body, nil error.
func TestGetObjectAbsent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	data, err := GetObject(context.Background(), srv.URL)
	if err != nil || len(data) != 0 {
		t.Fatalf("GetObject absent = %v, %d bytes; want nil error", err, len(data))
	}
}
