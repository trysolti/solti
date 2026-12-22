// fakevm — the fake-VM agent-loop probe (change 003 §2 item 5, the W4/W5
// residual "real agent session end-to-end on k3s"): one pod acting as the
// worker VM closes the full §7.1 loop WITHOUT a real agent product:
//
//  1. soltivm-init (the real §7.2 binary, exec'd) performs the one-time
//     HTTPS bootstrap pull — token binding against the observed
//     provider_vm_id — and writes the bundle 0600,
//  2. this driver reads the bundle (prompt, tunnel join token + ws url,
//     callback token, chat_log_put_url),
//  3. connects the §7.3 worker tunnel (gateway WSS),
//  4. runs a turn: relay frame out, §7.3 heartbeat (turn_running), then
//     uploads chat.jsonl to the presigned PUT,
//  5. §7.3 finish — the scheduler lands tearing_down → teardown → sync.
//
// Usage: fakevm -api URL -gateway ws://…/tunnel -vm-id ID [-bundle-out
// /tmp/bundle.json] [-timeout 4m]; SOLTI_VM_TOKEN comes from the env
// (the harness extracts it from the fake provider's user-data sink
// capture — exactly what a real cloud would deliver as user-data).
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"time"

	"github.com/gorilla/websocket"
)

func die(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "fakevm: "+format+"\n", args...)
	os.Exit(1)
}

type bundle struct {
	Session struct {
		Prompt string `json:"prompt"`
		Image  string `json:"image"`
	} `json:"session"`
	Tunnel struct {
		JoinToken string `json:"join_token"`
		WSURL     string `json:"ws_url"`
	} `json:"tunnel"`
	CallbackToken string `json:"callback_token"`
	ChatLogPut    string `json:"chat_log_put_url"`
}

func main() {
	api := flag.String("api", "", "solti-api base URL")
	gateway := flag.String("gateway", "", "gateway tunnel ws:// URL (override; default = bundle ws_url)")
	vmID := flag.String("vm-id", os.Getenv("SOLTI_PROVIDER_VM_ID"), "observed provider VM id (§7.2 binding)")
	bundleOut := flag.String("bundle-out", "/tmp/solti/bundle.json", "bundle output path (soltivm-init)")
	timeout := flag.Duration("timeout", 4*time.Minute, "overall deadline")
	turnSleep := flag.Duration("turn", 2*time.Second, "turn dwell before finish")
	flag.Parse()

	if *api == "" || *vmID == "" {
		die("-api and -vm-id are required")
	}
	deadline := time.Now().Add(*timeout)

	// 1. The real §7.2 bootstrap pull (soltivm-init from PATH; it
	// retries while the API/scheduler settle).
	cmd := exec.Command("soltivm-init",
		"-api-url", *api,
		"-token", os.Getenv("SOLTI_VM_TOKEN"),
		"-region", "fake",
		"-vm-id", *vmID,
		"-out", *bundleOut,
		"-timeout", (*timeout - 30*time.Second).String())
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Env = append(os.Environ(), "SOLTI_BUNDLE_OUT="+*bundleOut)
	if err := cmd.Run(); err != nil {
		die("soltivm-init: %v", err)
	}
	raw, err := os.ReadFile(*bundleOut)
	if err != nil {
		die("read bundle: %v", err)
	}
	var b bundle
	if err := json.Unmarshal(raw, &b); err != nil {
		die("parse bundle: %v", err)
	}
	if b.CallbackToken == "" || b.Tunnel.JoinToken == "" {
		die("bundle missing callback/join tokens")
	}
	fmt.Printf("fakevm: bootstrap bundle received (prompt %q, chat_log_put %v)\n",
		b.Session.Prompt, b.ChatLogPut != "")

	// 2. Tunnel connect (worker side) — the §7.3 WSS. An explicit
	// -gateway wins (in-cluster harness runs where the bundle's public
	// ws_url may not resolve).
	wURL := *gateway
	if wURL == "" {
		wURL = b.Tunnel.WSURL
	}
	if wURL == "" {
		die("no tunnel ws url (bundle ws_url empty and -gateway unset)")
	}
	conn, _, err := dialWS(wURL, "Bearer "+b.Tunnel.JoinToken)
	if err != nil {
		die("tunnel dial: %v", err)
	}
	defer conn.Close()
	fmt.Printf("fakevm: tunnel connected (%s)\n", wURL)

	// 3. Turn: relay one frame to any viewers, hold the tunnel open.
	_ = conn.SetWriteDeadline(deadline)
	if err := conn.WriteMessage(1, []byte("fakevm turn frame")); err != nil {
		die("tunnel write: %v", err)
	}
	// Drain control frames (viewer counts) briefly so the gateway's
	// pushes don't back up.
	go func() {
		for {
			_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}()

	// 4. §7.3 heartbeat: turn_running (idle-kill suppression feed).
	mustPost(*api+"/internal/vm/heartbeat", b.CallbackToken,
		map[string]any{"viewers": 0, "turn_running": true})
	fmt.Println("fakevm: heartbeat turn_running=true")

	// 5. chat.jsonl upload at the presigned PUT (the §9.1-style
	// transcript key for cron-linked sessions; session prefix otherwise).
	if b.ChatLogPut != "" {
		chat := `{"role":"user","content":"fakevm agent loop ` + fmt.Sprint(time.Now().Unix()) + `"}`
		mustPut(b.ChatLogPut, []byte(chat))
		fmt.Printf("fakevm: chat.jsonl uploaded (%d bytes)\n", len(chat))
	} else {
		fmt.Println("fakevm: no chat_log_put in bundle (no storage provider); skipping upload")
	}

	time.Sleep(*turnSleep)

	// 6. §7.3 finish — scheduler lands tearing_down → teardown + sync.
	finish := mustPost(*api+"/internal/vm/finish", b.CallbackToken,
		map[string]any{"viewers": 0, "turn_running": false, "exit_state": "ok"})
	fmt.Printf("fakevm: finish posted (HTTP %d) — teardown + sync expected\n", finish)

	fmt.Printf("PASS: fakevm agent loop (bootstrap pull → tunnel → turn → chat upload → finish)\n")
}

// mustPost POSTs a §7.3 callback; non-2xx is fatal (the contract).
func mustPost(url, bearer string, body map[string]any) int {
	raw, _ := json.Marshal(body)
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(raw))
	if err != nil {
		die("post %s: %v", url, err)
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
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

// mustPut uploads the chat transcript to the presigned URL.
func mustPut(url string, body []byte) {
	req, err := http.NewRequest(http.MethodPut, url, bytes.NewReader(body))
	if err != nil {
		die("put: %v", err)
	}
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		die("put %s: %v", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		probe, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
		die("put %s: HTTP %d: %s", url, resp.StatusCode, probe)
	}
}

// dialWS dials the worker tunnel with the bundle's join token.
func dialWS(url, bearer string) (*websocket.Conn, *http.Response, error) {
	hdr := map[string][]string{"Authorization": {bearer}}
	return websocket.DefaultDialer.Dial(url, hdr)
}
