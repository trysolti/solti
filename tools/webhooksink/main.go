// webhooksink — the G-CRON harness's completion-webhook receiver
// (solti-oss spec §9.1, §13): captures POSTed webhook bodies + the
// signature header so the harness can verify the §9.1 HMAC and payload
// shape. Endpoints:
//
//	POST /*anywhere   → capture (raw body + X-Solti-Signature + UA)
//	GET  /_requests   → JSON array of captures
//	POST /_reset      → clear captures
//	GET  /healthz     → 200
package main

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"sync"
)

type capture struct {
	Path      string            `json:"path"`
	Body      string            `json:"body"`
	Signature string            `json:"signature"`
	Headers   map[string]string `json:"headers"`
}

type sink struct {
	mu       sync.Mutex
	requests []capture
}

func main() {
	s := &sink{}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("POST /_reset", func(w http.ResponseWriter, _ *http.Request) {
		s.mu.Lock()
		s.requests = nil
		s.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("GET /_requests", func(w http.ResponseWriter, _ *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(s.requests)
	})
	// The webhook path itself: any other POST captures.
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "post here", http.StatusMethodNotAllowed)
			return
		}
		body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		headers := map[string]string{}
		for k := range r.Header {
			headers[k] = r.Header.Get(k)
		}
		s.mu.Lock()
		s.requests = append(s.requests, capture{
			Path:      r.URL.Path,
			Body:      string(body),
			Signature: r.Header.Get("X-Solti-Signature"),
			Headers:   headers,
		})
		s.mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	addr := os.Getenv("SOLTI_WEBHOOKSINK_LISTEN")
	if addr == "" {
		addr = ":8092"
	}
	_ = http.ListenAndServe(addr, mux)
}
