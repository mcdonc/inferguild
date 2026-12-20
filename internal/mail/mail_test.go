package mail

import (
	"bufio"
	"net"
	"strings"
	"testing"
	"time"
)

// scratch is the issue's scratch SMTP listener: a minimal relay on
// a loopback port that records what one client sent and speaks
// enough of RFC 5321 for net/smtp to complete a transaction.
type scratch struct {
	ln       net.Listener
	from     string
	to       string
	data     string
	starttls bool
}

// serveScratch listens on 127.0.0.1 and serves one SMTP session in
// the background. The exchange is fixed: greeting, EHLO (with
// STARTTLS advertised when asked), MAIL, RCPT, DATA, QUIT.
func serveScratch(t *testing.T, advertiseSTARTTLS bool) *scratch {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	s := &scratch{ln: ln, starttls: advertiseSTARTTLS}
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		r := bufio.NewReader(conn)
		w := bufio.NewWriter(conn)
		say := func(line string) {
			w.WriteString(line + "\r\n")
			w.Flush()
		}
		say("220 scratch relay ready")
		inData := false
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return
			}
			cmd := strings.TrimRight(line, "\r\n")
			if inData {
				if cmd == "." {
					inData = false
					say("250 accepted")
					continue
				}
				s.data += cmd + "\n"
				continue
			}
			switch {
			case strings.HasPrefix(strings.ToUpper(cmd), "EHLO"),
				strings.HasPrefix(strings.ToUpper(cmd), "HELO"):
				say("250-scratch greets you")
				if s.starttls {
					say("250 STARTTLS")
				} else {
					say("250 OK")
				}
			case strings.HasPrefix(strings.ToUpper(cmd), "STARTTLS"):
				say("454 TLS not available in the scratch")
			case strings.HasPrefix(strings.ToUpper(cmd), "MAIL FROM:"):
				s.from = strings.TrimPrefix(cmd, "MAIL FROM:")
				say("250 ok")
			case strings.HasPrefix(strings.ToUpper(cmd), "RCPT TO:"):
				s.to = strings.TrimPrefix(cmd, "RCPT TO:")
				say("250 ok")
			case strings.HasPrefix(strings.ToUpper(cmd), "DATA"):
				say("354 go ahead")
				inData = true
			case strings.HasPrefix(strings.ToUpper(cmd), "QUIT"):
				say("221 bye")
				return
			default:
				say("250 ok")
			}
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		<-done
	})
	return s
}

// TestSendAgainstScratchListener is the acceptance proof: the mint's
// mail rides a real SMTP conversation to a scratch listener, and the
// message arrives whole — headers, body, and the envelope the relay
// saw.
func TestSendAgainstScratchListener(t *testing.T) {
	s := serveScratch(t, false)
	sender := &SMTP{Addr: s.ln.Addr().String(), From: "hall@guild.example"}
	body := "You are invited.\n\n  reason here\n\n  http://x/invite/inv_A\n"
	if err := sender.Send(
		"cy@example.com", "your invitation", body,
	); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if s.from != "<hall@guild.example>" || s.to != "<cy@example.com>" {
		// net/smtp wraps both envelope addresses in angle brackets.
		t.Fatalf("envelope = %q → %q", s.from, s.to)
	}
	for _, want := range []string{
		"Subject: your invitation",
		"From: hall@guild.example",
		"To: cy@example.com",
		"Message-ID: <",
		"reason here",
		"http://x/invite/inv_A",
	} {
		if !strings.Contains(s.data, want) {
			t.Errorf("message lacks %q:\n%s", want, s.data)
		}
	}
}

// TestSendFailsOnDeadRelay pins the degradation the issue demands:
// a dead relay is an error, the caller's signal to log loudly and
// leave the mint standing.
func TestSendFailsOnDeadRelay(t *testing.T) {
	// Port 1 on the loopback: nothing listens there.
	sender := &SMTP{Addr: "127.0.0.1:1", From: "hall@guild.example"}
	if err := sender.Send(
		"cy@example.com", "subject", "body",
	); err == nil {
		t.Fatal("a dead relay was accepted silently")
	}
}

// TestSendBoundsAHungRelay pins the hang budget: a relay that
// accepts the TCP connection and then never speaks fails the send
// inside the conversation's budget instead of parking the sender
// forever.
func TestSendBoundsAHungRelay(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	accepted := make(chan struct{})
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		close(accepted)
		// Hold the socket open, say nothing.
		time.Sleep(5 * time.Second)
		conn.Close()
	}()
	t.Cleanup(func() { _ = ln.Close() })

	sender := &SMTP{
		Addr: ln.Addr().String(), From: "hall@guild.example",
		Timeout: 300 * time.Millisecond,
	}
	done := make(chan error, 1)
	go func() { done <- sender.Send("cy@example.com", "s", "b") }()
	select {
	case <-accepted:
	case <-time.After(2 * time.Second):
		t.Fatal("the relay never accepted the connection")
	}
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a hung relay was not an error")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the hung relay parked the sender past its budget")
	}
}

// TestRenderDots pins the RFC 5321 dot-stuffing: a body line that
// starts with a dot travels doubled, so it cannot end the DATA
// early.
func TestRenderDots(t *testing.T) {
	msg := string(render(
		"hall@guild.example", "cy@example.com", "subject",
		"first\n.hidden\nlast",
	))
	if !strings.Contains(msg, "..hidden\r\n") {
		t.Errorf("leading dot not stuffed:\n%s", msg)
	}
	if !strings.HasSuffix(msg, "last\r\n.\r\n") {
		t.Errorf("message does not end with the terminator:\n%s", msg)
	}
}

// TestSendRefusesHeaderBreaks pins the injection gate: a line break
// in the recipient or the subject never reaches the wire.
func TestSendRefusesHeaderBreaks(t *testing.T) {
	s := serveScratch(t, false)
	sender := &SMTP{Addr: s.ln.Addr().String(), From: "hall@guild.example"}
	if err := sender.Send(
		"cy@example.com\r\nBcc: x@y", "subject", "body",
	); err == nil {
		t.Error("a line-broken recipient was accepted")
	}
	if err := sender.Send(
		"cy@example.com", "subject\r\nBcc: x@y", "body",
	); err == nil {
		t.Error("a line-broken subject was accepted")
	}
	if s.from != "" {
		t.Errorf("a refused mail reached the relay (%q)", s.from)
	}
}
