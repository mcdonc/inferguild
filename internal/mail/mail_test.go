package mail

import (
	"bufio"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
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
	cert     *tls.Certificate
}

// serveScratch listens on 127.0.0.1 and serves one SMTP session in
// the background. The exchange is fixed: greeting, EHLO (with
// STARTTLS advertised when asked), MAIL, RCPT, DATA, QUIT.
func serveScratch(t *testing.T, advertiseSTARTTLS bool) *scratch {
	t.Helper()
	return serveScratchOn(t, "127.0.0.1:0", advertiseSTARTTLS, nil)
}

// serveScratchOn is serveScratch on a chosen listen address, with
// an optional certificate: when cert is non-nil and STARTTLS is
// advertised, the relay completes the handshake with it — the shape
// of a real postfix on loopback, offering a certificate the dial
// host cannot match (#322).
func serveScratchOn(
	t *testing.T,
	addr string,
	advertiseSTARTTLS bool,
	cert *tls.Certificate,
) *scratch {
	t.Helper()
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	s := &scratch{ln: ln, starttls: advertiseSTARTTLS, cert: cert}
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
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
				if s.cert == nil {
					say("454 TLS not available in the scratch")
					continue
				}
				say("220 ready to start TLS")
				tlsConn := tls.Server(
					conn,
					&tls.Config{Certificates: []tls.Certificate{*s.cert}},
				)
				if err := tlsConn.Handshake(); err != nil {
					return
				}
				conn = tlsConn
				r = bufio.NewReader(conn)
				w = bufio.NewWriter(conn)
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

// selfSignedCert mints a throwaway self-signed certificate: no CA
// stands behind it, and its names match no dial host. It is the
// shape of the certificate a loopback relay presents — the box's own
// postfix offering the public hostname's cert — and the shape the
// hall must not refuse on loopback (#322).
func selfSignedCert(t *testing.T, dnsNames ...string) *tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	tmpl := x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "scratch.example.com"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		DNSNames:              dnsNames,
	}
	der, err := x509.CreateCertificate(
		rand.Reader, &tmpl, &tmpl, &key.PublicKey, key,
	)
	if err != nil {
		t.Fatalf("create certificate: %v", err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parse certificate: %v", err)
	}
	return &tls.Certificate{
		Certificate: [][]byte{der},
		PrivateKey:  key,
		Leaf:        leaf,
	}
}

// TestSendThroughSelfSignedLoopbackRelay is #322's acceptance proof:
// a relay on loopback advertising STARTTLS with a certificate the
// dial host cannot match — the box's own postfix, offering the public
// hostname's cert — completes the session. All three loopback forms
// take the skip branch: 127.0.0.1, ::1, and localhost.
func TestSendThroughSelfSignedLoopbackRelay(t *testing.T) {
	for _, tc := range []struct{ name, listen, dial string }{
		{"ipv4", "127.0.0.1:0", "127.0.0.1"},
		{"ipv6", "[::1]:0", "::1"},
		{"localhost", "localhost:0", "localhost"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "ipv6" {
				probe, err := net.Listen("tcp", "[::1]:0")
				if err != nil {
					t.Skipf("no IPv6 loopback: %v", err)
				}
				_ = probe.Close()
			}
			s := serveScratchOn(
				t, tc.listen, true,
				selfSignedCert(t, "scratch.example.com"),
			)
			_, port, err := net.SplitHostPort(s.ln.Addr().String())
			if err != nil {
				t.Fatalf("split listener addr: %v", err)
			}
			sender := &SMTP{
				Addr: net.JoinHostPort(tc.dial, port),
				From: "hall@guild.example",
			}
			body := "You are invited.\n\n  reason here\n"
			if err := sender.Send(
				"cy@example.com", "your invitation", body,
			); err != nil {
				t.Fatalf("Send through a self-signed loopback relay: %v", err)
			}
			if !strings.Contains(s.data, "Subject: your invitation") {
				t.Errorf("message lacks the subject:\n%s", s.data)
			}
		})
	}
}

// TestSendRefusesUntrustedCertOffLoopback pins the other half of
// #322: strict verification survives for every relay that is not the
// box's own. A self-signed certificate on a non-loopback relay fails
// the handshake — the same class of failure the hall saw in
// production before the loopback branch.
func TestSendRefusesUntrustedCertOffLoopback(t *testing.T) {
	addr := nonLoopbackIP(t)
	// The address is bindable-in-name-only on some machines; a
	// listen failure there is an environment gap, not a defect.
	probe, err := net.Listen("tcp", net.JoinHostPort(addr, "0"))
	if err != nil {
		t.Skipf("cannot bind a relay to %s: %v", addr, err)
	}
	_ = probe.Close()
	s := serveScratchOn(
		t, net.JoinHostPort(addr, "0"), true,
		selfSignedCert(t, "scratch.example.com"),
	)
	sender := &SMTP{
		Addr: s.ln.Addr().String(),
		From: "hall@guild.example",
	}
	err = sender.Send("cy@example.com", "your invitation", "body")
	if err == nil {
		t.Fatal("an untrusted certificate off loopback was accepted")
	}
	if !strings.Contains(err.Error(), "certificate") &&
		!strings.Contains(err.Error(), "x509") {
		t.Errorf("the failure is not a certificate failure: %v", err)
	}
}

// nonLoopbackIP returns the machine's first non-loopback IPv4
// address, for binding a relay the dial host cannot be. Skips the
// test when the machine has none.
func nonLoopbackIP(t *testing.T) string {
	t.Helper()
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatalf("interface addrs: %v", err)
	}
	for _, ai := range addrs {
		var ip net.IP
		switch v := ai.(type) {
		case *net.IPNet:
			ip = v.IP
		case *net.IPAddr:
			ip = v.IP
		}
		if ip == nil || ip.To4() == nil ||
			ip.IsLoopback() || ip.IsLinkLocalUnicast() {
			continue
		}
		return ip.String()
	}
	t.Skip("no non-loopback IPv4 address to bind a relay to")
	return ""
}

// TestIsLoopbackHost pins the detection the skip branch keys on: the
// literal loopback addresses and the name localhost, and nothing
// else.
func TestIsLoopbackHost(t *testing.T) {
	yes := []string{
		"127.0.0.1", "127.0.1.1", "::1", "localhost", "LOCALHOST",
	}
	no := []string{
		"relay.example.com", "arctor.repoze.org",
		"10.0.0.1", "192.168.1.1", "0.0.0.0",
		"localhost.example.com", "",
	}
	for _, h := range yes {
		if !isLoopbackHost(h) {
			t.Errorf("isLoopbackHost(%q) = false, want true", h)
		}
	}
	for _, h := range no {
		if isLoopbackHost(h) {
			t.Errorf("isLoopbackHost(%q) = true, want false", h)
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
