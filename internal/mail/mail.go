// Package mail is the guildhall's outbound mail: the transport the
// invite mint sends through (#117), and the same transport #121's
// founder mail and #122's doorbells will ride. Plain SMTP, no
// credentials and no TLS-by-default: phase 0's relay is the guild's
// own, on a trusted network, and the configuration surface stays
// two flags (--smtp-addr, --smtp-from). A relay advertising
// STARTTLS is verified against the dial host, except for a loopback
// relay (127.0.0.1, ::1, or localhost), which skips the certificate
// check (#322): a MITM there requires prior control of the machine,
// at which point the certificate buys nothing. A refusal splits in
// two (#323): the 4xx family is temporary, and SendWithRetry
// retries it inside a bounded budget on fresh conversations; a
// permanent refusal (5xx) or an exhausted budget ends the loop and
// hands the error back. A configured relay that refuses the message
// is then the caller's error to log loudly — invites are
// load-bearing mail, so a dead relay is an error line, not a quiet
// warning.
package mail

import (
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/smtp"
	"strings"
	"time"
)

// Sender is anything that can put one mail in one mailbox. The
// guildhall holds one; tests hold a fake.
type Sender interface {
	Send(to, subject, body string) error
}

// sessionBudget is the default whole-conversation budget: a relay
// that accepts the TCP connection and then stalls cannot park the
// sender past it.
const sessionBudget = 30 * time.Second

// errQuitDelivered marks a failure in the quit phase: the DATA was
// already accepted — the 250 to the closing dot — and the mail sits
// in the relay's queue. The conversation's exit is not the mail's
// fate: a relay that answers QUIT with the 4xx family's closing
// reply (421 is legitimate at shutdown, RFC 5321 §4.3.2) must not
// earn a retry, because the retry would deliver the mail twice.
// SendWithRetry reads the marker and stops (#323).
var errQuitDelivered = errors.New("mail: quit after delivery")

// SMTP sends through a plain SMTP relay at Addr (host:port),
// using From as the envelope and header sender. STARTTLS is used
// when the relay advertises it; plain text is the fallback, not a
// failure.
type SMTP struct {
	Addr string // host:port of the relay
	From string // the sender address the mail carries
	// Timeout bounds the whole conversation after the dial: the
	// greeting, STARTTLS, MAIL through QUIT. Zero takes the
	// default (30s); the dial itself keeps its own 10s. A relay
	// that accepts and stalls fails inside the budget, and the
	// caller logs the failure — no mail ever hangs forever.
	Timeout time.Duration
}

// Send delivers one plain-text mail, one attempt: it never
// retries. A greylist window runs minutes and outlives the
// session, and some callers (the absence sweep) retry on their own
// cadence, so the retry budget is the caller's choice —
// SendWithRetry carries it (#323). The recipient address and the
// subject are header content: a line break in either is an
// injection, not a typo, and the send refuses both before the
// conversation starts. The body is safe by construction (DATA is
// dot-stuffed by render). The subject is stripped to ASCII before
// it goes on the wire: a high-order byte in a header value makes the
// relay classify the message as requiring SMTPUTF8 delivery, and a
// recipient whose MX does not advertise SMTPUTF8 is then refused
// with a permanent 5.6.7 — the mail bounces, and the bounce, which
// embeds the same header, bounces with it, so the loss is invisible
// (#401).
//
// The message carries the
// headers a real mail client expects — From, To, Subject, Date,
// Message-ID, MIME — so the invite survives spam filters better
// than a bare DATA blob, and threading stays sane when #121's
// notifications join.
func (s *SMTP) Send(to, subject, body string) error {
	if s.Addr == "" || s.From == "" || to == "" {
		return fmt.Errorf("mail: send needs relay, from, and to, not empties")
	}
	subject = stripHighOrder(subject)
	if breaks(to) || breaks(subject) {
		return fmt.Errorf(
			"mail: recipient and subject cannot carry a line break",
		)
	}
	host, _, err := net.SplitHostPort(s.Addr)
	if err != nil {
		return fmt.Errorf("mail: relay %q: %w", s.Addr, err)
	}
	budget := s.Timeout
	if budget <= 0 {
		budget = sessionBudget
	}
	c, err := s.dial(host, budget)
	if err != nil {
		return err
	}
	defer c.Close()
	if err := sendOn(c, s.From, to, subject, body); err != nil {
		return err
	}
	if err := c.Quit(); err != nil {
		return fmt.Errorf("%w: %w", errQuitDelivered, err)
	}
	return nil
}

func (s *SMTP) dial(host string, budget time.Duration) (*smtp.Client, error) {
	conn, err := net.DialTimeout("tcp", s.Addr, 10*time.Second)
	if err != nil {
		return nil, fmt.Errorf("mail: dial %s: %w", s.Addr, err)
	}
	if err := conn.SetDeadline(time.Now().Add(budget)); err != nil {
		conn.Close()
		return nil, fmt.Errorf("mail: deadline %s: %w", s.Addr, err)
	}
	c, err := smtp.NewClient(conn, host)
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("mail: greet %s: %w", s.Addr, err)
	}
	if ok, _ := c.Extension("STARTTLS"); ok {
		cfg := &tls.Config{ServerName: host}
		// The loopback relay is the box's own postfix (#322):
		// it presents the public hostname's certificate, and
		// the dial host is an address the certificate never
		// covers. Skip the check there; everywhere else it
		// stands. Encryption never falls back to plain text —
		// the session is still TLS, only the check is skipped.
		if isLoopbackHost(host) {
			cfg.InsecureSkipVerify = true
		}
		if err := c.StartTLS(cfg); err != nil {
			c.Close()
			return nil, fmt.Errorf("mail: starttls %s: %w", s.Addr, err)
		}
	}
	return c, nil
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func sendOn(
	c *smtp.Client,
	from, to, subject, body string,
) error {
	if err := c.Mail(from); err != nil {
		return fmt.Errorf("mail: MAIL FROM: %w", err)
	}
	if err := c.Rcpt(to); err != nil {
		return fmt.Errorf("mail: RCPT TO %s: %w", to, err)
	}
	w, err := c.Data()
	if err != nil {
		return fmt.Errorf("mail: DATA: %w", err)
	}
	if _, err := w.Write(
		render(from, to, subject, body),
	); err != nil {
		w.Close()
		return fmt.Errorf("mail: write body: %w", err)
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("mail: end body: %w", err)
	}
	return nil
}

func breaks(s string) bool {
	return strings.ContainsAny(s, "\r\n")
}

// stripHighOrder removes every non-ASCII byte from a subject. A
// subject carrying a high-order byte — an em-dash, an accent, an
// emoji — makes the relay classify the message as requiring SMTPUTF8
// delivery, and a recipient whose MX does not advertise SMTPUTF8 is
// refused with a permanent 5.6.7 (#401). Multi-byte runes are made of
// high-order bytes, so a byte sweep drops whole runes and never
// splits one; invalid UTF-8 loses its stray bytes, and the result is
// pure ASCII either way. An ASCII subject comes back unchanged, byte
// for byte.
func stripHighOrder(s string) string {
	ascii := true
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			ascii = false
			break
		}
	}
	if ascii {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] < 0x80 {
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

func render(from, to, subject, body string) []byte {
	var b strings.Builder
	fmt.Fprintf(&b, "From: %s\r\n", from)
	fmt.Fprintf(&b, "To: %s\r\n", to)
	fmt.Fprintf(&b, "Subject: %s\r\n", subject)
	fmt.Fprintf(&b, "Date: %s\r\n", time.Now().UTC().Format(time.RFC1123Z))
	fmt.Fprintf(&b, "Message-ID: <%s@%s>\r\n", messageID(), domain(from))
	b.WriteString("MIME-Version: 1.0\r\n")
	b.WriteString("Content-Type: text/plain; charset=utf-8\r\n\r\n")
	// Dot-stuffing: RFC 5321 doubles a leading dot so the body
	// cannot end the DATA early.
	lines := strings.Split(strings.ReplaceAll(body, "\r\n", "\n"), "\n")
	for _, line := range lines {
		if strings.HasPrefix(line, ".") {
			b.WriteString(".")
		}
		b.WriteString(line)
		b.WriteString("\r\n")
	}
	b.WriteString(".\r\n")
	return []byte(b.String())
}

func domain(addr string) string {
	if _, d, ok := strings.Cut(addr, "@"); ok && d != "" {
		return d
	}
	return "localhost"
}

func messageID() string {
	raw := make([]byte, 8)
	if _, err := rand.Read(raw); err != nil {
		return "0"
	}
	return hex.EncodeToString(raw)
}
