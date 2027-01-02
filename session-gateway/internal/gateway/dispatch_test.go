package gateway

// §9.1 prompt auto-dispatch: a worker attach to a cron-linked session's
// room triggers the Dispatcher lookup and the gateway-issued
// solti:dispatch control frame; plain sessions (ok=false) get nothing;
// a failed lookup is best-effort (logged, dropped).

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	coreauth "github.com/trysolti/solti/internal/auth"
)

type stubDispatcher struct {
	prompt string
	runID  string
	ok     bool
	err    error

	mu      sync.Mutex
	calls   int
	session string
}

func (d *stubDispatcher) Dispatch(_ context.Context, sessionID string) (string, string, bool, error) {
	d.mu.Lock()
	d.calls++
	d.session = sessionID
	d.mu.Unlock()
	return d.prompt, d.runID, d.ok, d.err
}

func (d *stubDispatcher) stats() (int, string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.calls, d.session
}

func newDispatchTestGateway(t *testing.T, disp Dispatcher) (*Gateway, *httptest.Server, *coreauth.TokenIssuer) {
	t.Helper()
	gw, err := New(Config{
		JWTSecret:  []byte(testSecret),
		Dispatcher: disp,
		Log:        slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("gateway.New: %v", err)
	}
	t.Cleanup(gw.Close)
	srv := httptest.NewServer(gw.Mux())
	t.Cleanup(srv.Close)
	ti, err := coreauth.NewTokenIssuer([]byte(testSecret))
	if err != nil {
		t.Fatal(err)
	}
	return gw, srv, ti
}

func TestCronDispatchOnWorkerAttach(t *testing.T) {
	disp := &stubDispatcher{prompt: "run the cron task", runID: "run-77", ok: true}
	_, srv, ti := newDispatchTestGateway(t, disp)

	worker := dial(t, wsURL(srv, "/tunnel", ""), joinToken(t, ti, "sess-cron-9"))

	// The dispatch control frame arrives (gateway-issued, §9.1); the
	// viewer-count frame may arrive first.
	var frame struct {
		Solti  string `json:"solti"`
		Prompt string `json:"prompt"`
		RunID  string `json:"run_id"`
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			t.Fatal("no solti:dispatch frame in time")
		}
		payload, _ := readFrame(t, worker, remaining)
		if err := json.Unmarshal(payload, &frame); err != nil || frame.Solti != "dispatch" {
			continue // viewer-count controls etc.
		}
		break
	}
	if frame.Prompt != "run the cron task" || frame.RunID != "run-77" {
		t.Fatalf("dispatch frame = %+v", frame)
	}
	if calls, session := disp.stats(); calls != 1 || session != "sess-cron-9" {
		t.Fatalf("dispatcher calls = %d session=%s", calls, session)
	}
}

func TestCronDispatchSkipsNonCronSessions(t *testing.T) {
	disp := &stubDispatcher{ok: false} // API says: not cron / already dispatched / not live
	_, srv, ti := newDispatchTestGateway(t, disp)

	worker := dial(t, wsURL(srv, "/tunnel", ""), joinToken(t, ti, "sess-plain"))
	viewer := dial(t, wsURL(srv, "/view", "session=sess-plain"), accessToken(t, ti, "u"))

	// A viewer payload still relays; NO dispatch frame ever arrives.
	if err := viewer.WriteMessage(websocket.TextMessage, []byte("hello")); err != nil {
		t.Fatalf("viewer write: %v", err)
	}
	payload, _ := readPayload(t, worker, 2*time.Second)
	if string(payload) != "hello" {
		t.Fatalf("unexpected payload %q", payload)
	}
	if calls, _ := disp.stats(); calls != 1 {
		t.Fatalf("dispatcher calls = %d, want exactly the attach-time lookup", calls)
	}
}

func TestCronDispatchLookupFailureIsBestEffort(t *testing.T) {
	disp := &stubDispatcher{err: context.DeadlineExceeded}
	_, srv, ti := newDispatchTestGateway(t, disp)

	worker := dial(t, wsURL(srv, "/tunnel", ""), joinToken(t, ti, "sess-fail"))
	viewer := dial(t, wsURL(srv, "/view", "session=sess-fail"), accessToken(t, ti, "u"))

	// The room keeps working after the failed lookup (payload relay).
	if err := viewer.WriteMessage(websocket.TextMessage, []byte("still-alive")); err != nil {
		t.Fatalf("viewer write: %v", err)
	}
	payload, _ := readPayload(t, worker, 2*time.Second)
	if string(payload) != "still-alive" {
		t.Fatalf("unexpected payload %q", payload)
	}
	if calls, _ := disp.stats(); calls != 1 {
		t.Fatalf("dispatcher calls = %d, want 1 (no retry storm)", calls)
	}
}

func TestAPIDispatcherSignsAndParses(t *testing.T) {
	// The production dispatcher against a stub API: signature verified,
	// dispatched response parsed; dispatched:false → ok=false.
	var seenSig string
	var seenBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		seenSig, seenBody = r.Header.Get("X-Solti-Gateway-Signature"), body
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"dispatched":true,"prompt":"p-from-api","run_id":"run-9"}`))
	}))
	t.Cleanup(srv.Close)
	d := NewAPIDispatcher(srv.URL, []byte(testSecret))
	prompt, runID, ok, err := d.Dispatch(context.Background(), "sess-x")
	if err != nil || !ok || prompt != "p-from-api" || runID != "run-9" {
		t.Fatalf("Dispatch = %q %q %v %v", prompt, runID, ok, err)
	}
	if !coreauth.VerifyPayloadSignature([]byte(testSecret), seenBody, seenSig) {
		t.Fatalf("request signature invalid: %q", seenSig)
	}
	if !strings.Contains(string(seenBody), "sess-x") {
		t.Fatalf("request body = %q", seenBody)
	}

	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"dispatched":false,"reason":"not a cron session"}`))
	}))
	t.Cleanup(srv2.Close)
	d2 := NewAPIDispatcher(srv2.URL, []byte(testSecret))
	if _, _, ok2, _ := d2.Dispatch(context.Background(), "sess-y"); ok2 {
		t.Fatal("dispatched:false returned ok=true")
	}

	srv3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(srv3.Close)
	d3 := NewAPIDispatcher(srv3.URL, []byte(testSecret))
	if _, _, _, err3 := d3.Dispatch(context.Background(), "sess-z"); err3 == nil {
		t.Fatal("500 swallowed")
	}
}

func TestCronDispatchRetriesTransientOutcomes(t *testing.T) {
	// Transient outcomes (spawn commit / boot settling) retry within the
	// bounded window; a later attempt dispatches.
	mu := sync.Mutex{}
	attempts := 0
	disp := stubFunc(func(sessionID string) (string, string, bool, error) {
		mu.Lock()
		defer mu.Unlock()
		attempts++
		if attempts < 3 {
			return "", "", false, &transientDispatchError{reason: "session not live (scheduled)"}
		}
		return "late prompt", "run-late", true, nil
	})
	_, srv, ti := newDispatchTestGateway(t, disp)
	worker := dial(t, wsURL(srv, "/tunnel", ""), joinToken(t, ti, "sess-race"))
	var frame struct {
		Solti  string `json:"solti"`
		Prompt string `json:"prompt"`
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			t.Fatal("no dispatch frame after transient retries")
		}
		payload, _ := readFrame(t, worker, remaining)
		if err := json.Unmarshal(payload, &frame); err != nil || frame.Solti != "dispatch" {
			continue // viewer-count controls
		}
		break
	}
	if frame.Prompt != "late prompt" {
		t.Fatalf("frame = %+v", frame)
	}
	mu.Lock()
	defer mu.Unlock()
	if attempts != 3 {
		t.Fatalf("attempts = %d, want 3 (two transient + one success)", attempts)
	}
}

func TestCronDispatchNeverRetriesPermanentOutcomes(t *testing.T) {
	attempts := 0
	var mu sync.Mutex
	disp := stubFunc(func(sessionID string) (string, string, bool, error) {
		mu.Lock()
		defer mu.Unlock()
		attempts++
		return "", "", false, nil // permanent: not cron / already dispatched
	})
	_, srv, ti := newDispatchTestGateway(t, disp)
	dial(t, wsURL(srv, "/tunnel", ""), joinToken(t, ti, "sess-perm"))
	// The join-time goroutine resolves once; the permanent outcome must
	// never be re-probed (well past dispatchAttempts × backoff).
	time.Sleep(1500 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if attempts != 1 {
		t.Fatalf("attempts = %d, want exactly 1 (permanent outcomes never retry)", attempts)
	}
}

type stubFunc func(sessionID string) (prompt, runID string, ok bool, err error)

func (f stubFunc) Dispatch(_ context.Context, sessionID string) (string, string, bool, error) {
	return f(sessionID)
}

// Contract regression: the dispatch control frame MUST carry "solti" as
// the first key — the harness's parseControl fast path requires it
// (payload[1:8]); a map-built frame orders keys alphabetically and the
// dispatch is silently classified as payload (live cron leg, G-CRON).
func TestDispatchControlFrameSoltiFirst(t *testing.T) {
	frame := dispatchControlFrame("the prompt", "run-1")
	if !bytes.HasPrefix(frame, []byte(`{"solti":"dispatch"`)) {
		t.Fatalf("dispatch frame = %s, want {\"solti\":\"dispatch\",...} prefix", frame)
	}
	var ctrl struct {
		Solti  string `json:"solti"`
		Prompt string `json:"prompt"`
		RunID  string `json:"run_id"`
	}
	if err := json.Unmarshal(frame, &ctrl); err != nil || ctrl.Solti != "dispatch" || ctrl.Prompt != "the prompt" || ctrl.RunID != "run-1" {
		t.Fatalf("dispatch frame fields = %s (%v)", frame, err)
	}
}
