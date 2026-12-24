package main

// The doorbell's lane (#121): a queued proposal produces exactly
// one email to --notify-email carrying the member, the model id,
// the digests, the claimed quant/context, and the approve command
// — proven against a scratch SMTP listener, the same proof the
// transport itself runs in internal/mail. A dead relay is pinned
// beside it: one warning line, the draft still queued, intact,
// and approvable.

import (
	"bufio"
	"bytes"
	"log/slog"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/catalog"
	"github.com/mcdonc/inferguild/internal/identity"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/mail"
	"github.com/mcdonc/inferguild/protocol"
)

// scratchMsg is one transaction the scratch relay accepted.
type scratchMsg struct {
	from string
	to   string
	data string
}

// scratchRelay is the test's loopback MTA: it speaks enough RFC
// 5321 for net/smtp to complete a transaction and records every
// message it accepted on a channel.
type scratchRelay struct {
	ln    net.Listener
	mails chan scratchMsg
}

// serveScratch listens on the loopback and relays in the
// background until the test ends.
func serveScratch(t *testing.T) *scratchRelay {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	s := &scratchRelay{ln: ln, mails: make(chan scratchMsg, 8)}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			s.serveOne(conn)
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		<-done
	})
	return s
}

// serveOne drives one SMTP session: greeting, EHLO, MAIL, RCPT,
// DATA, QUIT. The accepted message lands on the channel.
func (s *scratchRelay) serveOne(conn net.Conn) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	r := bufio.NewReader(conn)
	w := bufio.NewWriter(conn)
	say := func(line string) {
		w.WriteString(line + "\r\n")
		w.Flush()
	}
	say("220 scratch relay ready")
	var msg scratchMsg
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
				s.mails <- msg
				continue
			}
			msg.data += cmd + "\n"
			continue
		}
		switch {
		case strings.HasPrefix(strings.ToUpper(cmd), "EHLO"),
			strings.HasPrefix(strings.ToUpper(cmd), "HELO"):
			say("250-scratch greets you")
			say("250 OK")
		case strings.HasPrefix(strings.ToUpper(cmd), "MAIL FROM:"):
			msg.from = strings.TrimPrefix(cmd, "MAIL FROM:")
			say("250 ok")
		case strings.HasPrefix(strings.ToUpper(cmd), "RCPT TO:"):
			msg.to = strings.TrimPrefix(cmd, "RCPT TO:")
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
}

// wait returns the next accepted message, failing the test when
// none arrives within 5s.
func (s *scratchRelay) wait(t *testing.T) scratchMsg {
	t.Helper()
	select {
	case m := <-s.mails:
		return m
	case <-time.After(5 * time.Second):
		t.Fatal("the doorbell never rang: no mail arrived")
		return scratchMsg{}
	}
}

// lockedBuffer is a log sink safe for the doorbell's goroutine.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// bufferLogger is a slog over the locked buffer.
func bufferLogger(b *lockedBuffer) *slog.Logger {
	return slog.New(slog.NewTextHandler(b, nil))
}

// laneFixtures boots the doorbell's world: a bound node→member
// pair and a ledger for the queue.
func laneFixtures(t *testing.T) (identity.Store, *ledger.Store) {
	t.Helper()
	led, err := ledger.Open(
		t.TempDir() + "/ledger.db",
	)
	if err != nil {
		t.Fatalf("ledger: %v", err)
	}
	t.Cleanup(func() { _ = led.Close() })
	nodes := identity.NewMap(map[string]string{
		"n_daemon": "ntok_daemon",
	})
	if err := nodes.Bind("n_daemon", "daemon"); err != nil {
		t.Fatalf("bind: %v", err)
	}
	return nodes, led
}

// laneFrame is the draft the test's daemon proposes: the claimed
// facts and a one-file measured set.
func laneFrame() *protocol.ModelPropose {
	return &protocol.ModelPropose{
		Model:     "qwen3-14b-q4",
		Container: "gguf",
		Quant:     "q4_k_m",
		Context:   32768,
		Engine:    "llama.cpp",
		Files: []protocol.ModelFile{{
			Name: "qwen3-14b-q4.gguf", SHA256: hexOf('c'), Bytes: 1000,
		}},
	}
}

// TestFounderMailLane is the acceptance proof: one queued proposal
// drives exactly one email to the founder's inbox, and the mail
// carries who proposed what, the digests, the claimed facts, and
// the approve line.
func TestFounderMailLane(t *testing.T) {
	s := serveScratch(t)
	nodes, led := laneFixtures(t)
	fm := &founderMail{
		sender: &mail.SMTP{Addr: s.ln.Addr().String(), From: "hall@g.example"},
		to:     "founder@g.example",
		guild:  "testguild",
		log:    discardLogger(),
	}
	intake := proposalIntakeOf(nodes, led, discardLogger(), fm)
	intake("n_daemon", laneFrame())

	msg := s.wait(t)
	if msg.from != "<hall@g.example>" ||
		msg.to != "<founder@g.example>" {
		t.Fatalf("envelope = %q → %q", msg.from, msg.to)
	}
	for _, want := range []string{
		"Subject: testguild: catalog blessing pending — daemon / qwen3-14b-q4",
		"To: founder@g.example",
		"member     daemon",
		"node       n_daemon",
		"model      qwen3-14b-q4",
		"container  gguf",
		"quant      q4_k_m",
		"context    32768",
		"engine     llama.cpp",
		"qwen3-14b-q4.gguf",
		"sha256 " + hexOf('c'),
		"bytes  1000",
		"guild catalog approve daemon qwen3-14b-q4",
		"guild catalog deny daemon qwen3-14b-q4 --reason",
	} {
		if !strings.Contains(msg.data, want) {
			t.Errorf("mail lacks %q:\n%s", want, msg.data)
		}
	}
	digest, ok := catalog.FilesDigest(laneFrame().Files)
	if !ok || !strings.Contains(msg.data, digest) {
		t.Errorf("mail lacks the set digest %q:\n%s", digest, msg.data)
	}
	// The draft that rang the bell is queued behind it.
	p, err := led.PendingProposal("daemon", "qwen3-14b-q4")
	if err != nil || p == nil {
		t.Fatalf("the mailed draft is not queued: %v, %v", p, err)
	}
	// Exactly one mail per proposal: only one send exists in the
	// code, and it fired (the relay answered). The sleep only bounds
	// how long the test listens for a duplicate that would have to
	// come from a code bug landing within it.
	time.Sleep(250 * time.Millisecond)
	select {
	case extra := <-s.mails:
		t.Errorf("one proposal mailed twice:\n%s", extra.data)
	default:
	}
}

// TestFounderMailDeadRelay pins the failure posture: a dead relay
// costs one warning line — the proposal stays queued, intact, and
// approvable.
func TestFounderMailDeadRelay(t *testing.T) {
	nodes, led := laneFixtures(t)
	var sink lockedBuffer
	log := bufferLogger(&sink)
	fm := &founderMail{
		// Port 1 on the loopback: nothing listens there.
		sender: &mail.SMTP{Addr: "127.0.0.1:1", From: "hall@g.example"},
		to:     "founder@g.example",
		guild:  "testguild",
		log:    log,
	}
	intake := proposalIntakeOf(nodes, led, log, fm)
	intake("n_daemon", laneFrame())

	deadline := time.Now().Add(5 * time.Second)
	for {
		if strings.Contains(sink.String(), "founder notice failed") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no warning line for the dead relay:\n%s", sink.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
	// The draft survives the dead relay, whole and decidable.
	p, err := led.PendingProposal("daemon", "qwen3-14b-q4")
	if err != nil || p == nil {
		t.Fatalf("the proposal did not survive the dead relay: %v, %v", p, err)
	}
	if _, err := led.DecideProposal(
		"daemon", "qwen3-14b-q4", ledger.ProposalApproved, "", time.Now(),
	); err != nil {
		t.Fatalf("the queued draft is not approvable: %v", err)
	}
}

// TestFounderMailOff pins the off shape: no inbox configured, the
// doorbell is nil and the intake queues exactly as before — no
// send, no panic.
func TestFounderMailOff(t *testing.T) {
	if fm := founderMailOf(
		notifyCfg{}, "", "g", discardLogger(),
	); fm != nil {
		t.Fatalf("an empty inbox built a doorbell: %+v", fm)
	}
	nodes, led := laneFixtures(t)
	var fm *founderMail
	intake := proposalIntakeOf(nodes, led, discardLogger(), fm)
	intake("n_daemon", laneFrame())
	deadline := time.Now().Add(5 * time.Second)
	for {
		p, err := led.PendingProposal("daemon", "qwen3-14b-q4")
		if err == nil && p != nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the off-shape intake never queued the draft")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestNotifyValidate pins the flag rules: a From without an inbox
// is refused; every other shape boots.
func TestNotifyValidate(t *testing.T) {
	fromOnly := notifyCfg{from: "hall@g.example"}
	if err := fromOnly.validate(); err == nil {
		t.Error("a From without an inbox was accepted")
	}
	for _, c := range []notifyCfg{
		{},
		{email: "founder@g.example"},
		{email: "founder@g.example", from: "hall@g.example"},
	} {
		c := c
		if err := (&c).validate(); err != nil {
			t.Errorf("validate(%+v) = %v, want nil", c, err)
		}
	}
}

// TestNotifySenderOf pins the transport's resolution: the relay is
// the hall's flag or the loopback default, the From is the
// override or the inbox itself.
func TestNotifySenderOf(t *testing.T) {
	off := notifyCfg{}
	if s := off.senderOf("relay:25"); s != nil {
		t.Fatalf("an empty inbox built a sender: %+v", s)
	}
	plain := notifyCfg{email: "founder@g.example"}
	for _, tc := range []struct {
		smtpAddr string
		wantAddr string
		wantFrom string
	}{
		{smtpAddr: "", wantAddr: "127.0.0.1:25", wantFrom: "founder@g.example"},
		{smtpAddr: "relay:2525", wantAddr: "relay:2525",
			wantFrom: "founder@g.example"},
	} {
		s, ok := plain.senderOf(tc.smtpAddr).(*mail.SMTP)
		if !ok {
			t.Fatalf("senderOf(%q) is not an SMTP sender", tc.smtpAddr)
		}
		if s.Addr != tc.wantAddr || s.From != tc.wantFrom {
			t.Errorf("senderOf(%q) = %s from %s, want %s from %s",
				tc.smtpAddr, s.Addr, s.From, tc.wantAddr, tc.wantFrom)
		}
	}
	override := notifyCfg{
		email: "founder@g.example", from: "hall@g.example",
	}
	s, ok := override.senderOf("relay:25").(*mail.SMTP)
	if !ok {
		t.Fatal("senderOf did not build an SMTP sender")
	}
	if s.From != "hall@g.example" {
		t.Errorf("the From override was ignored: %s", s.From)
	}
}

// TestNotifyNote pins the boot block's founder-mail line: the off
// shape claims no
// segment, the on shape names the inbox and the relay in force,
// and a doorbell with no queue behind it claims nothing either —
// the runServer warning names the missing flags instead.
func TestNotifyNote(t *testing.T) {
	if got := notifyNote(notifyCfg{}, "", true); got != "" {
		t.Errorf("an off doorbell claimed %q", got)
	}
	if got := notifyNote(
		notifyCfg{email: "founder@g.example"}, "", false,
	); got != "" {
		t.Errorf("a queueless doorbell claimed %q", got)
	}
	want := "founder mail: blessing notices to founder@g.example" +
		", verdict mail to members via 127.0.0.1:25"
	if got := notifyNote(
		notifyCfg{email: "founder@g.example"}, "", true,
	); got != want {
		t.Errorf("note = %q, want %q", got, want)
	}
	want = "founder mail: blessing notices to founder@g.example" +
		", verdict mail to members via relay:2525"
	if got := notifyNote(
		notifyCfg{email: "founder@g.example"}, "relay:2525", true,
	); got != want {
		t.Errorf("note = %q, want %q", got, want)
	}
}
