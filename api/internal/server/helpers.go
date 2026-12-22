package server

import (
	"context"
	"net/http"
	"sync"
	"time"
)

// contextT aliases context.Context for internal signatures.
type contextAlias = context.Context

// contextWithTimeout derives a bounded context from the request.
func contextWithTimeout(r *http.Request, d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(r.Context(), d)
}

// withUserID attaches the authenticated user id to the request context.
func withUserID(r *http.Request, userID string) context.Context {
	return context.WithValue(r.Context(), ctxUserID, userID)
}

// withIdentity attaches the resolved caller identity (JWT user or sk_
// key, §4) to the request context.
func withIdentity(r *http.Request, id Identity) context.Context {
	return context.WithValue(r.Context(), identityKey{}, id)
}

// LoginThrottle rate-limits login attempts per email (§4: "rate-limited,
// Redis token bucket"). The production Redis bucket lands with the
// scheduler's Redis wiring (W3); the fixed-window memory limiter below
// is the W2 default.
type LoginThrottle interface {
	Allow(email string) bool
	Fail(email string)
}

// FixedWindowThrottle is an in-process fixed-window limiter.
type FixedWindowThrottle struct {
	mu       sync.Mutex
	failures map[string]*throttleEntry
	// MaxFailures per window; Window length.
	MaxFailures int
	Window      time.Duration
	now         func() time.Time
}

type throttleEntry struct {
	failures  int
	windowEnd time.Time
}

// NewFixedWindowThrottle builds the default W2 login limiter.
func NewFixedWindowThrottle(maxFailures int, window time.Duration) *FixedWindowThrottle {
	return &FixedWindowThrottle{
		failures:    map[string]*throttleEntry{},
		MaxFailures: maxFailures,
		Window:      window,
		now:         time.Now,
	}
}

// Allow reports whether a login attempt for email may proceed.
func (t *FixedWindowThrottle) Allow(email string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.failures == nil {
		t.failures = map[string]*throttleEntry{}
	}
	entry, ok := t.failures[email]
	if !ok || t.now().After(entry.windowEnd) {
		return true
	}
	return entry.failures < t.MaxFailures
}

// Fail records a failed attempt for email.
func (t *FixedWindowThrottle) Fail(email string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	entry, ok := t.failures[email]
	if !ok || now.After(entry.windowEnd) {
		t.failures[email] = &throttleEntry{failures: 1, windowEnd: now.Add(t.Window)}
		return
	}
	entry.failures++
}
