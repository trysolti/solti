package gateway

// The two §7.3 WS endpoints. Both authenticate on the HTTP upgrade:
// /tunnel requires the §7.2 bundle's tunnel_join token (typ
// tunnel_join, subject = agent-session id → room), /view requires a §4
// access JWT. Browsers cannot set Authorization headers on WebSocket,
// so both accept ?token= as a documented fallback.

import (
	"net/http"
)

// handleTunnel upgrades the worker connection (§7.3: the worker
// connects outbound from the VM).
func (g *Gateway) handleTunnel(w http.ResponseWriter, r *http.Request) {
	token := bearerOrQuery(r)
	if token == "" {
		g.rejectWS(w, r, http.StatusUnauthorized, "tunnel join token required (§7.2 bundle)")
		return
	}
	sessionID, err := g.verifyJoin(token)
	if err != nil {
		g.rejectWS(w, r, http.StatusUnauthorized, "invalid tunnel join token")
		return
	}
	ws, err := g.upgrader.Upgrade(w, r, nil)
	if err != nil {
		return // Upgrade already replied
	}
	c := &conn{
		ws:   ws,
		send: make(chan outbound, 256),
		done: make(chan struct{}),
		room: g.roomFor(sessionID),
		kind: "worker",
	}
	c.join()
}

// handleView upgrades a human viewer connection (§7.3) for the
// ?session= room.
func (g *Gateway) handleView(w http.ResponseWriter, r *http.Request) {
	token := bearerOrQuery(r)
	if token == "" {
		g.rejectWS(w, r, http.StatusUnauthorized, "access token required (§4)")
		return
	}
	if _, err := g.verifyViewer(token); err != nil {
		g.rejectWS(w, r, http.StatusUnauthorized, "invalid access token")
		return
	}
	sessionID := r.URL.Query().Get("session")
	if sessionID == "" {
		g.rejectWS(w, r, http.StatusBadRequest, "session is required")
		return
	}
	ws, err := g.upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	c := &conn{
		ws:   ws,
		send: make(chan outbound, 256),
		done: make(chan struct{}),
		room: g.roomFor(sessionID),
		kind: "viewer",
	}
	c.join()
}
