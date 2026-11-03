// Package mail sends plain-text mail through the local sendmail.
package mail

import (
	"context"
	"fmt"
	"mime"
	"strings"
	"time"

	"dioskuri/internal/execx"
	"dioskuri/internal/paths"
)

// Message is a plain-text mail.
type Message struct {
	From    string
	To      string
	Subject string
	Body    string
}

// Render builds the RFC 5322 message.
func (m Message) Render(now time.Time) string {
	var b strings.Builder
	fmt.Fprintf(&b, "From: %s\r\n", m.From)
	fmt.Fprintf(&b, "To: %s\r\n", m.To)
	fmt.Fprintf(&b, "Subject: %s\r\n", mime.QEncoding.Encode("utf-8", m.Subject))
	fmt.Fprintf(&b, "Date: %s\r\n", now.Format(time.RFC1123Z))
	b.WriteString("MIME-Version: 1.0\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: 8bit\r\n\r\n")
	b.WriteString(strings.ReplaceAll(m.Body, "\n", "\r\n"))
	return b.String()
}

// Send delivers m with sendmail.
func Send(ctx context.Context, r execx.Runner, m Message) error {
	cmd := execx.Cmd{
		Path:  paths.Sendmail,
		Args:  []string{"-i", "-f", m.From, "--", m.To},
		Stdin: strings.NewReader(m.Render(time.Now())),
	}
	if _, err := r.Run(ctx, cmd); err != nil {
		return fmt.Errorf("sendmail: %w", err)
	}
	return nil
}
