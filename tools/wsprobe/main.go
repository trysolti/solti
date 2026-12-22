// wsprobe — the G-PACK cross-pod bridge probe (solti-oss spec §7.3,
// §10.2, §13). A tiny WebSocket client acting as both tunnel endpoints:
//
//	wsprobe mint -secret S -typ tunnel_join -sub <session>   → prints a JWT
//	wsprobe prove -viewer URL -tunnel URL -secret S -session S
//	wsprobe cronproof -tunnel URL -api URL -secret S -session S
//
// `cronproof` is the G-CRON worker-side contract probe (§9.1): it acts
// as the VM's agent runtime — connects the tunnel, receives the
// gateway-issued solti:dispatch control frame (the auto-dispatched
// prompt), heartbeats turn_running (the §8 idle-kill suppression feed),
// and posts finish — driving the §9 lifecycle so the harness can
// observe teardown + sync + webhook.
//
// `prove` dials the worker side (tunnel_join token) on ONE gateway pod
// and the human-viewer side (access token) on ANOTHER pod, then proves
// the §10.2 contract over `gw:tunnel:{session}`:
//   - the worker receives the viewer-count control frame
//     {"solti":"viewers","count":1}
//   - a viewer payload frame reaches the worker and its ECHO reaches
//     the viewer back (both directions cross pods via Redis Pub/Sub)
//
// Exit 0 + "PASS" line on success; non-zero + reason otherwise.
package main

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/gorilla/websocket"
)

func die(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "wsprobe: FAIL: "+format+"\n", args...)
	os.Exit(1)
}

// mintJWT builds the §4 HS256 token shape the solti control plane
// issues (sub/iss/aud/iat/exp + typ).
func mintJWT(secret []byte, typ, sub string, ttl time.Duration) string {
	now := time.Now()
	header := b64JSON([]byte(`{"alg":"HS256","typ":"JWT"}`))
	claims, _ := json.Marshal(map[string]any{
		"sub": sub, "iss": "solti-api", "aud": "solti",
		"iat": now.Unix(), "exp": now.Add(ttl).Unix(), "typ": typ,
	})
	body := b64JSON(claims)
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(header + "." + body))
	return header + "." + body + "." + b64JSON(mac.Sum(nil))
}

func b64JSON(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func main() {
	if len(os.Args) < 2 {
		die("usage: wsprobe mint|prove …")
	}
	switch os.Args[1] {
	case "mint":
		cmd := flag.NewFlagSet("mint", flag.ExitOnError)
		secret := cmd.String("secret", "", "SOLTI_JWT_SECRET value")
		typ := cmd.String("typ", "access", "access | tunnel_join")
		sub := cmd.String("sub", "user", "subject (user id or agent-session id)")
		ttl := cmd.Duration("ttl", time.Hour, "token TTL")
		_ = cmd.Parse(os.Args[2:])
		if *secret == "" {
			die("mint: -secret is required")
		}
		fmt.Println(mintJWT([]byte(*secret), *typ, *sub, *ttl))
	case "prove":
		cmd := flag.NewFlagSet("prove", flag.ExitOnError)
		viewerURL := cmd.String("viewer", "", "viewer WS URL (pod A): ws://host/view?session=S")
		tunnelURL := cmd.String("tunnel", "", "worker WS URL (pod B): ws://host/tunnel")
		secret := cmd.String("secret", "", "SOLTI_JWT_SECRET value")
		session := cmd.String("session", "", "agent-session id (room)")
		timeout := cmd.Duration("timeout", 20*time.Second, "overall deadline")
		_ = cmd.Parse(os.Args[2:])
		prove(*viewerURL, *tunnelURL, []byte(*secret), *session, *timeout)
	case "cronproof":
		cmd := flag.NewFlagSet("cronproof", flag.ExitOnError)
		tunnelURL := cmd.String("tunnel", "", "worker WS URL: ws://host/tunnel")
		apiURL := cmd.String("api", "", "solti-api base URL (§7.3 callbacks)")
		secret := cmd.String("secret", "", "SOLTI_JWT_SECRET value")
		session := cmd.String("session", "", "agent-session id (room)")
		turnSleep := cmd.Duration("turn-sleep", 2*time.Second, "turn_running dwell (idle-kill suppression window)")
		timeout := cmd.Duration("timeout", 60*time.Second, "overall deadline")
		_ = cmd.Parse(os.Args[2:])
		cronproof(*tunnelURL, *apiURL, []byte(*secret), *session, *turnSleep, *timeout)
	default:
		die("unknown subcommand %q", os.Args[1])
	}
}

// cronproof plays the §9.1 worker-side contract: tunnel connect →
// solti:dispatch control frame (the auto-dispatched prompt) → §7.3
// heartbeat with turn_running=true (idle-kill suppression feed) →
// §7.3 finish (exit_state ok) → the API lands tearing_down and the
// scheduler completes teardown + sync + webhook.
func cronproof(tunnelURL, apiURL string, secret []byte, session string, turnSleep, timeout time.Duration) {
	if tunnelURL == "" || apiURL == "" || session == "" || len(secret) == 0 {
		die("cronproof: -tunnel, -api, -secret and -session are required")
	}
	deadline := time.Now().Add(timeout)

	// 1. Tunnel connect (worker side; the §7.2 bundle's join token).
	conn, _, err := dialWSURL(tunnelURL, "Bearer "+mintJWT(secret, "tunnel_join", session, time.Hour))
	if err != nil {
		die("worker dial %s: %v", tunnelURL, err)
	}
	defer conn.Close()
	fmt.Printf("cronproof: tunnel connected (session %s)\n", session)

	// 2. Await the solti:dispatch control frame — the §9.1 proof that
	// the prompt auto-dispatched on tunnel connect.
	var prompt, runID string
	for {
		_ = conn.SetReadDeadline(deadline)
		_, payload, err := conn.ReadMessage()
		if err != nil {
			die("await dispatch frame: %v", err)
		}
		var ctrl map[string]any
		if json.Unmarshal(payload, &ctrl) == nil && ctrl["solti"] == "dispatch" {
			p, _ := ctrl["prompt"].(string)
			r, _ := ctrl["run_id"].(string)
			prompt, runID = p, r
			break
		}
	}
	if prompt == "" {
		die("dispatch frame carried an empty prompt")
	}
	fmt.Printf("cronproof: prompt dispatched on tunnel connect (run %s): %q\n", runID, prompt)

	// 3. §7.3 heartbeat with turn_running=true, no viewers — the
	// idle-kill suppression feed (the session must survive >15m).
	callback := mintJWT(secret, "vm_callback", session, time.Hour)
	_ = postJSON(&http.Client{Timeout: 10 * time.Second}, strings.TrimRight(apiURL, "/")+"/internal/vm/heartbeat", callback,
		map[string]any{"viewers": 0, "turn_running": true})
	fmt.Println("cronproof: heartbeat turn_running=true, viewers=0 (§8 idle-kill suppression armed)")

	// 4. Dwell in the turn (the harness window for suppression checks).
	time.Sleep(turnSleep)

	// 5. §7.3 finish — turn completed; the API lands tearing_down and
	// the scheduler immediately tears down + syncs + fires the webhook.
	finishStatus := postJSON(&http.Client{Timeout: 10 * time.Second}, strings.TrimRight(apiURL, "/")+"/internal/vm/finish", callback,
		map[string]any{"viewers": 0, "turn_running": false, "exit_state": "ok"})
	fmt.Printf("cronproof: finish posted (status %d) — teardown + sync + webhook expected\n", finishStatus)

	fmt.Printf("PASS: cron dispatch + turn lifecycle contract (session %s)\n", session)
}

// postJSON POSTs a §7.3 callback; non-2xx is fatal (the contract).
func postJSON(client *http.Client, url, bearer string, body map[string]any) int {
	raw, _ := json.Marshal(body)
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(raw))
	if err != nil {
		die("post %s: %v", url, err)
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		die("post %s: %v", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		probe, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
		die("post %s: HTTP %d: %s", url, resp.StatusCode, probe)
	}
	return resp.StatusCode
}

// dialWSURL dials a websocket with a bearer header (separate from the
// prove helper so both stay single-purpose).
func dialWSURL(url, bearer string) (*websocket.Conn, *http.Response, error) {
	hdr := map[string][]string{"Authorization": {bearer}}
	return websocket.DefaultDialer.Dial(url, hdr)
}

func prove(viewerURL, tunnelURL string, secret []byte, session string, timeout time.Duration) {
	if viewerURL == "" || tunnelURL == "" || session == "" || len(secret) == 0 {
		die("prove: -viewer, -tunnel, -secret and -session are required")
	}
	deadline := time.Now().Add(timeout)

	// Worker side first (pod B): tunnel_join token, subject = session.
	workerToken := mintJWT(secret, "tunnel_join", session, time.Hour)
	workerConn, _, err := dial(tunnelURL, "Bearer "+workerToken)
	if err != nil {
		die("worker dial %s: %v", tunnelURL, err)
	}
	defer workerConn.Close()

	// Viewer side (pod A): access token + ?session=.
	viewerToken := mintJWT(secret, "access", "probe-user", time.Hour)
	sep := "?"
	if strings.Contains(viewerURL, "?") {
		sep = "&"
	}
	viewerConn, _, err := dial(viewerURL+sep+"session="+session, "Bearer "+viewerToken)
	if err != nil {
		die("viewer dial %s: %v", viewerURL, err)
	}
	defer viewerConn.Close()

	probeID := fmt.Sprintf("solti-bridge-probe-%d", time.Now().UnixNano())

	sawViewerCount := make(chan int, 8)
	sawEcho := make(chan string, 8)
	errCh := make(chan error, 2)

	// Worker reader: control frames report the viewer count; payload
	// frames are ECHOED back (the fake agent runtime).
	go func() {
		for {
			_ = workerConn.SetReadDeadline(deadline)
			_, payload, err := workerConn.ReadMessage()
			if err != nil {
				errCh <- fmt.Errorf("worker read: %w", err)
				return
			}
			if strings.HasPrefix(string(payload), `{"solti":`) {
				var ctrl map[string]any
				if json.Unmarshal(payload, &ctrl) == nil && ctrl["solti"] == "viewers" {
					if n, ok := ctrl["count"].(float64); ok {
						sawViewerCount <- int(n)
					}
				}
				continue
			}
			workerConn.WriteMessage(websocket.TextMessage, payload) //nolint:errcheck // probe echo
		}
	}()

	// Viewer reader: waits for the echo.
	go func() {
		for {
			_ = viewerConn.SetReadDeadline(deadline)
			_, payload, err := viewerConn.ReadMessage()
			if err != nil {
				errCh <- fmt.Errorf("viewer read: %w", err)
				return
			}
			sawEcho <- string(payload)
		}
	}()

	// Viewer writes the probe payload (pod A → worker on pod B).
	time.Sleep(300 * time.Millisecond) // let the bridge settle
	if err := viewerConn.WriteMessage(websocket.TextMessage, []byte(probeID)); err != nil {
		die("viewer write: %v", err)
	}

	countSeen := false
	echoSeen := false
	for !(countSeen && echoSeen) {
		select {
		case n := <-sawViewerCount:
			if n >= 1 {
				countSeen = true
				fmt.Printf("wsprobe: worker saw viewer count %d\n", n)
			}
		case msg := <-sawEcho:
			if msg == probeID {
				echoSeen = true
				fmt.Printf("wsprobe: viewer received cross-pod echo %q\n", msg)
			}
		case err := <-errCh:
			die("%v (countSeen=%v echoSeen=%v)", err, countSeen, echoSeen)
		case <-time.After(time.Until(deadline)):
			die("deadline exceeded (countSeen=%v echoSeen=%v)", countSeen, echoSeen)
		}
	}
	entropy, _ := rand.Read(make([]byte, 8)) //nolint:errcheck // probe marker
	_ = entropy
	fmt.Printf("PASS: cross-pod bridge verified (viewer pod A → worker pod B, session %s)\n", session)
}

func dial(url, bearer string) (*websocket.Conn, *interface{}, error) {
	hdr := map[string][]string{"Authorization": {bearer}}
	conn, resp, err := websocket.DefaultDialer.Dial(url, hdr)
	var holder *interface{}
	if resp != nil {
		_ = resp.Body.Close()
	}
	return conn, holder, err
}
