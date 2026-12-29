package mail

import (
	"bufio"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"math/big"
	"net"
	"strings"
	"testing"
	"time"
)

type scratch struct {
	ln       net.Listener
	from     string
	to       string
	data     string
	starttls bool
	cert     *tls.Certificate
}

func serveScratch(t *testing.T) *scratch {
	t.Helper()
	return serveScratchOn(t, "127.0.0.1:0", false, nil)
}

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
			_, _ = w.WriteString(line + "\r\n")
			_ = w.Flush()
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

func TestSendAgainstScratchListener(t *testing.T) {
	s := serveScratch(t)
	sender := &SMTP{Addr: s.ln.Addr().String(), From: "hall@guild.example"}
	body := "You are invited.\n\n  reason here\n\n  http://x/invite/inv_A\n"
	if err := sender.Send(
		"cy@example.com", "your invitation", body,
	); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if s.from != "<hall@guild.example>" || s.to != "<cy@example.com>" {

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

func TestSendRefusesUntrustedCertOffLoopback(t *testing.T) {
	addr := nonLoopbackIP(t)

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
	// The refusal's identity is the TLS handshake's certificate-
	// verification failure, not its sentence: the x509 reason
	// underneath (hostname, trust anchor) depends on the fixture,
	// and tls.CertificateVerificationError covers all of them.
	var verifyErr *tls.CertificateVerificationError
	if !errors.As(err, &verifyErr) {
		t.Errorf("the failure is not a certificate failure: %v", err)
	}
}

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

func TestSendFailsOnDeadRelay(t *testing.T) {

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

		// The relay hangs on purpose: the connection stays open past
		// the sender's budget, and the budget is what the test pins.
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

func TestSendRefusesHeaderBreaks(t *testing.T) {
	s := serveScratch(t)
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
	// The strip runs before this refusal, and stripping can never
	// create a line break: \r and \n are ASCII and survive it. A
	// subject carrying both a high-order byte and a CRLF must
	// still be refused, not laundered by the strip.
	if err := sender.Send(
		"cy@example.com", "subject —\r\nBcc: x@y", "body",
	); err == nil {
		t.Error(
			"a subject carrying a high-order byte and a line " +
				"break was accepted",
		)
	}
	if s.from != "" {
		t.Errorf("a refused mail reached the relay (%q)", s.from)
	}
}

func TestStripHighOrder(t *testing.T) {
	for _, tc := range []struct{ name, in, want string }{
		{"ascii passes through", "your invitation", "your invitation"},
		{"empty stays empty", "", ""},
		{"em dash drops", "blessing pending — chrism9", "blessing pending  chrism9"},
		{"all-non-ascii empties", "—", ""},
		{"accents drop", "café Zürich", "caf Zrich"},
		{"emoji drops", "model 🚀", "model "},
		{"stray utf8 bytes drop", "bad\xffbyte", "badbyte"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := stripHighOrder(tc.in); got != tc.want {
				t.Errorf("stripHighOrder(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestSendStripsHighOrderFromSubject(t *testing.T) {
	s := serveScratch(t)
	sender := &SMTP{Addr: s.ln.Addr().String(), From: "hall@guild.example"}
	if err := sender.Send(
		"cy@example.com",
		"gemma: catalog blessing pending — chrism9 / gemma-4",
		"héllo — wörld body",
	); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if !strings.Contains(
		s.data,
		"Subject: gemma: catalog blessing pending  chrism9 / gemma-4\n",
	) {
		t.Errorf("subject not stripped to ascii:\n%s", s.data)
	}
	if !strings.Contains(s.data, "héllo — wörld body") {
		t.Errorf("body lost its utf8:\n%s", s.data)
	}
}

// scratchMode makes the scratch relay refuse at one stage: rcpt
// answers 550 after the envelope's from, data answers 500 at the
// DATA command, and drop closes the connection mid-body.
type scratchMode string

func serveFussyScratch(t *testing.T, mode scratchMode) *scratch {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	s := &scratch{ln: ln}
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		r := bufio.NewReader(conn)
		w := bufio.NewWriter(conn)
		say := func(line string) {
			_, _ = w.WriteString(line + "\r\n")
			_ = w.Flush()
		}
		say("220 fussy relay ready")
		sawData := false
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return
			}
			cmd := strings.TrimRight(line, "\r\n")
			switch {
			case strings.HasPrefix(strings.ToUpper(cmd), "EHLO"),
				strings.HasPrefix(strings.ToUpper(cmd), "HELO"):
				say("250 OK")
			case strings.HasPrefix(strings.ToUpper(cmd), "MAIL FROM:"):
				s.from = strings.TrimPrefix(cmd, "MAIL FROM:")
				say("250 OK")
			case strings.HasPrefix(strings.ToUpper(cmd), "RCPT TO:"):
				s.to = strings.TrimPrefix(cmd, "RCPT TO:")
				if mode == "rcpt" {
					say("550 mailbox unavailable")
				} else {
					say("250 OK")
				}
			case strings.ToUpper(cmd) == "DATA":
				if mode == "data" {
					say("500 no storage")
					continue
				}
				sawData = true
				say("354 go ahead")
				if mode == "drop" {
					_ = conn.Close()
					return
				}
			default:
				if !sawData {
					say("250 OK")
					continue
				}
				s.data += cmd + "\n"
			}
		}
	}()
	t.Cleanup(func() { _ = ln.Close() })
	return s
}

func TestSendRefusesAtTheEnvelopeStages(t *testing.T) {
	for _, tc := range []struct {
		mode scratchMode
		want string
	}{
		{"rcpt", "RCPT TO"},
		{"data", "DATA"},
		{"drop", "write body"},
		// A short body on a dropped connection fails at the final
		// dot's close instead of mid-write.
		{"drop", "end body"},
	} {
		s := serveFussyScratch(t, tc.mode)
		sender := &SMTP{
			Addr: s.ln.Addr().String(), From: "hall@guild.example",
		}
		// A long body fails mid-write; a short one reaches the final
		// dot's close. Both shapes run: the last entry's short body
		// is the one that reaches the close.
		body := strings.Repeat("line of body\r\n", 2000)
		if tc.want == "end body" {
			body = "short"
		}
		err := sender.Send("cy@example.com", "s", body)
		if err == nil {
			t.Errorf("mode %s: the send succeeded", tc.mode)
			continue
		}
		if !strings.Contains(err.Error(), tc.want) {
			t.Errorf("mode %s: refusal %q lacks %q", tc.mode, err, tc.want)
		}
	}
}

func TestSendRefusesEmptyAndMalformedSettings(t *testing.T) {
	sender := &SMTP{From: "hall@guild.example"}
	if err := sender.Send("", "s", "b"); err == nil {
		t.Fatal("an empty recipient accepted")
	}
	relay := serveScratch(t)
	sender = &SMTP{Addr: relay.ln.Addr().String(), From: "hall@x"}
	sender.Addr = "no-host-no-port"
	if err := sender.Send("cy@example.com", "s", "b"); err == nil {
		t.Fatal("a relay without a port accepted")
	}
}

func TestDomainFallsBackToLocalhost(t *testing.T) {
	if got := domain("bare-address"); got != "localhost" {
		t.Fatalf("domain(bare) = %q, want localhost", got)
	}
	if got := domain("a@"); got != "localhost" {
		t.Fatalf("domain(a@) = %q, want localhost", got)
	}
}
