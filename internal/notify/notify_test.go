package notify

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestSlackSenderPayload posts to an httptest incoming webhook and
// checks the payload shape ({"text": ...} with mrkdwn title/link).
func TestSlackSenderPayload(t *testing.T) {
	var got map[string]any
	srv := startCapture(t, &got)
	c := Channels{SlackURL: srv.URL}
	errs := c.Send(context.Background(), Message{
		Title: "acme/nightly — failed",
		Lines: []string{"exit: budget_exceeded", "est. cost: $0.0132"},
		Link:  "https://dash.example.com/org/o/project/p/crons",
	})
	if len(errs) != 0 {
		t.Fatalf("send errors = %v", errs)
	}
	text, _ := got["text"].(string)
	if text == "" {
		t.Fatalf("slack payload missing text: %v", got)
	}
	for _, want := range []string{"*acme/nightly — failed*", "exit: budget_exceeded", "<https://dash.example.com/org/o/project/p/crons|open in dashboard>"} {
		if !strings.Contains(text, want) {
			t.Fatalf("slack text %q missing %q", text, want)
		}
	}
}

// TestDiscordSenderPayload posts to an httptest webhook and checks the
// payload shape ({"content": ...} with markdown + the 2000-char cap).
func TestDiscordSenderPayload(t *testing.T) {
	var got map[string]any
	srv := startCapture(t, &got)
	c := Channels{DiscordURL: srv.URL}
	m := Message{Title: "acme/nightly — completed", Lines: []string{"duration: 42s"}}
	if errs := c.Send(context.Background(), m); len(errs) != 0 {
		t.Fatalf("send errors = %v", errs)
	}
	content, _ := got["content"].(string)
	if !strings.Contains(content, "**acme/nightly — completed**") || !strings.Contains(content, "duration: 42s") {
		t.Fatalf("discord content = %q", content)
	}
	if strings.Contains(content, "**bold markup") {
		t.Fatalf("unexpected markup: %q", content)
	}

	// The 2000-char Discord cap truncates gracefully.
	long := Message{Title: "t"}
	for i := 0; i < 300; i++ {
		long.Lines = append(long.Lines, "0123456789012345678901234567890123456789")
	}
	if out := long.Discord(); len([]rune(out)) > 2000 {
		t.Fatalf("discord output = %d chars, want <= 2000", len([]rune(out)))
	}
}

// TestDisabledChannelsSendNothing proves an unconfigured Channels is a
// no-op (no endpoints to hit).
func TestDisabledChannelsSendNothing(t *testing.T) {
	c := Channels{}
	if c.Enabled() {
		t.Fatal("empty channels reported enabled")
	}
	if errs := c.Send(context.Background(), Message{Title: "x"}); len(errs) != 0 {
		t.Fatalf("errors = %v", errs)
	}
}

// TestSMTPSend exercises the SMTP sender against a minimal in-process
// SMTP server (EHLO/MAIL/RCPT/DATA/QUIT).
func TestSMTPSend(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("no loopback listener available: %v", err)
	}
	dataCh := make(chan string, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		w := bufio.NewWriter(conn)
		r := bufio.NewReader(conn)
		writeLine := func(s string) { w.WriteString(s + "\r\n"); w.Flush() }
		writeLine("220 test.smtp ESMTP")
		inData := false
		var data strings.Builder
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return
			}
			cmd := strings.TrimSpace(line)
			if inData {
				if cmd == "." {
					writeLine("250 OK")
					inData = false
					dataCh <- data.String()
					continue
				}
				data.WriteString(line)
				continue
			}
			upper := strings.ToUpper(cmd)
			switch {
			case strings.HasPrefix(upper, "EHLO"), strings.HasPrefix(upper, "HELO"):
				writeLine("250-test.smtp")
				writeLine("250 AUTH PLAIN")
			case strings.HasPrefix(upper, "AUTH"):
				writeLine("235 2.7.0 Authentication successful")
			case strings.HasPrefix(upper, "MAIL FROM"), strings.HasPrefix(upper, "RCPT TO"):
				writeLine("250 OK")
			case strings.HasPrefix(upper, "DATA"):
				writeLine("354 End data with <CR><LF>.<CR><LF>")
				inData = true
			case strings.HasPrefix(upper, "QUIT"):
				writeLine("221 Bye")
				return
			default:
				writeLine("250 OK")
			}
		}
	}()
	t.Cleanup(func() { _ = ln.Close() })

	s := SMTP{Host: "127.0.0.1", Port: portOf(t, ln), Username: "u", Password: "p", From: "digests@example.com", StartTLS: true}
	if err := s.Send(Message{Title: "acme — daily digest", Lines: []string{"runs (UTC day): 3"}}); err != nil {
		t.Fatalf("smtp send: %v", err)
	}
	body := <-dataCh
	if !strings.Contains(body, "Subject: acme — daily digest") || !strings.Contains(body, "runs (UTC day): 3") {
		t.Fatalf("smtp body = %q", body)
	}
}

func portOf(t *testing.T, ln net.Listener) int {
	t.Helper()
	return ln.Addr().(*net.TCPAddr).Port
}

// startCapture is a 200-OK webhook that records the JSON body.
func startCapture(t *testing.T, into *map[string]any) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
		}
		var m map[string]any
		_ = json.Unmarshal(body, &m)
		*into = m
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestMessageRenderers(t *testing.T) {
	m := Message{Title: "p/c — skipped", Lines: []string{"skip reason: precheck"}, Link: "https://d/x"}
	if !strings.Contains(m.Slack(), "*p/c — skipped*") || !strings.Contains(m.Slack(), "<https://d/x|open in dashboard>") {
		t.Fatalf("slack = %q", m.Slack())
	}
	if !strings.Contains(m.Discord(), "**p/c — skipped**") || !strings.Contains(m.Discord(), "https://d/x") {
		t.Fatalf("discord = %q", m.Discord())
	}
	plain := m.Plain()
	if strings.ContainsAny(plain, "*<") || !strings.Contains(plain, "skip reason: precheck") {
		t.Fatalf("plain = %q", plain)
	}
}
