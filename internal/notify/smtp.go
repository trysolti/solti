// SMTP delivery (§3.1 notifications.smtp, §9.5 digests): Go stdlib
// net/smtp only — plain auth when credentials are configured, STARTTLS
// when enabled. One message per send; errors surface to the caller
// (best-effort across channels).
package notify

import (
	"fmt"
	"net/smtp"
	"strings"
	"time"
)

// Send delivers the message as a plain-text email (Subject = title).
func (s SMTP) Send(m Message) error {
	if s.From == "" {
		return fmt.Errorf("notifications.smtp.from is not configured")
	}
	addr := fmt.Sprintf("%s:%d", s.Host, s.Port)
	body := strings.Join([]string{
		"From: " + s.From,
		"To: " + s.From,
		"Subject: " + m.Title,
		"Date: " + time.Now().Format(time.RFC1123Z),
		"MIME-Version: 1.0",
		"Content-Type: text/plain; charset=utf-8",
		"",
		m.Plain(),
	}, "\r\n")
	auth := plainAuthOrNone(s)
	return smtp.SendMail(addr, auth, s.From, []string{s.From}, []byte(body))
}

// plainAuthOrNone returns plain auth only when credentials are
// configured — smtp.SendMail errors when auth is set but the relay
// advertises no AUTH extension.
func plainAuthOrNone(s SMTP) smtp.Auth {
	if s.Username == "" && s.Password == "" {
		return nil
	}
	return smtp.PlainAuth("", s.Username, s.Password, s.Host)
}
