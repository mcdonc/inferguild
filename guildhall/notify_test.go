package main

import (
	"bufio"
	"bytes"
	"context"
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
	"github.com/mcdonc/inferguild/internal/testutil"
	"github.com/mcdonc/inferguild/protocol"
)

type scratchMsg struct {
	from string
	to   string
	data string
}

type scratchRelay struct {
	ln    net.Listener
	mails chan scratchMsg
}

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

func (s *scratchRelay) serveOne(conn net.Conn) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	r := bufio.NewReader(conn)
	w := bufio.NewWriter(conn)
	say := func(line string) {
		_, _ = w.WriteString(line + "\r\n")
		_ = w.Flush()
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

func bufferLogger(b *lockedBuffer) *slog.Logger {
	return slog.New(slog.NewTextHandler(b, nil))
}

func laneFixtures(t *testing.T) (identity.Store, *ledger.Store) {
	ctx := context.Background()
	t.Helper()
	led, err := ledger.Open(ctx,
		t.TempDir()+"/ledger.db",
	)
	if err != nil {
		t.Fatalf("ledger: %v", err)
	}
	t.Cleanup(func() { _ = led.Close() })
	nodes := identity.NewMap(map[string]string{
		"n_daemon": "ntok_daemon",
	})
	if err := nodes.Bind(ctx, "n_daemon", "daemon"); err != nil {
		t.Fatalf("bind: %v", err)
	}
	return nodes, led
}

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

func TestFounderMailLane(t *testing.T) {
	ctx := context.Background()
	s := serveScratch(t)
	nodes, led := laneFixtures(t)
	fm := &founderMail{
		sender:  &mail.SMTP{Addr: s.ln.Addr().String(), From: "hall@g.example"},
		to:      "founder@g.example",
		guild:   "testguild",
		log:     discardLogger(),
		senders: newMailSenders(discardLogger()),
	}
	intake := proposalIntakeOf(nodes, led, discardLogger(), fm)
	intake("n_daemon", laneFrame())

	msg := s.wait(t)
	if msg.from != "<hall@g.example>" ||
		msg.to != "<founder@g.example>" {
		t.Fatalf("envelope = %q → %q", msg.from, msg.to)
	}
	for _, want := range []string{
		"Subject: testguild: catalog blessing pending - daemon / qwen3-14b-q4",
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

	p, err := led.PendingProposal(ctx, "daemon", "qwen3-14b-q4")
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

// TestFounderMailResend pins #523: the doorbell rings once per
// draft, not once per arrival. An identical re-send — the node
// daemon restarting and re-sending the same bytes — refreshes the
// pending row and stays silent. A re-send whose bytes changed
// carries new information, so it rings again with the new set.
func TestFounderMailResend(t *testing.T) {
	s := serveScratch(t)
	nodes, led := laneFixtures(t)
	var sink lockedBuffer
	log := bufferLogger(&sink)
	fm := &founderMail{
		sender:  &mail.SMTP{Addr: s.ln.Addr().String(), From: "hall@g.example"},
		to:      "founder@g.example",
		guild:   "testguild",
		log:     log,
		senders: newMailSenders(discardLogger()),
	}
	intake := proposalIntakeOf(nodes, led, log, fm)

	// The fresh draft rings once.
	intake("n_daemon", laneFrame())
	msg := s.wait(t)
	if !strings.Contains(msg.data, "qwen3-14b-q4") {
		t.Fatalf("the first notice lacks the model:\n%s", msg.data)
	}

	// The identical re-send refreshes the row and says nothing.
	intake("n_daemon", laneFrame())
	if !testutil.WaitUntil(5*time.Second, func() bool {
		return strings.Count(sink.String(), "model proposal queued") == 2
	}) {
		t.Fatalf("the re-send never queued:\n%s", sink.String())
	}
	// The same bounded listen window TestFounderMailLane's
	// duplicate check uses: a notice this re-send would fire is in
	// flight well inside it.
	time.Sleep(250 * time.Millisecond)
	select {
	case extra := <-s.mails:
		t.Errorf("an identical re-send mailed again:\n%s", extra.data)
	default:
	}

	// The re-measured set rings again, with the new bytes.
	changed := laneFrame()
	changed.Files[0].SHA256 = hexOf('d')
	changed.Files[0].Bytes = 2000
	intake("n_daemon", changed)
	msg = s.wait(t)
	for _, want := range []string{hexOf('d'), "2000"} {
		if !strings.Contains(msg.data, want) {
			t.Errorf("the changed re-send's notice lacks %q:\n%s", want, msg.data)
		}
	}
}

func TestFounderMailDeadRelay(t *testing.T) {
	ctx := context.Background()
	nodes, led := laneFixtures(t)
	var sink lockedBuffer
	log := bufferLogger(&sink)
	fm := &founderMail{

		sender:  &mail.SMTP{Addr: "127.0.0.1:1", From: "hall@g.example"},
		to:      "founder@g.example",
		guild:   "testguild",
		log:     log,
		senders: newMailSenders(log),
	}
	intake := proposalIntakeOf(nodes, led, log, fm)
	intake("n_daemon", laneFrame())

	if !testutil.WaitUntil(5*time.Second, func() bool {
		return strings.Contains(sink.String(), "founder notice failed")
	}) {
		t.Fatalf("no warning line for the dead relay:\n%s", sink.String())
	}

	p, err := led.PendingProposal(ctx, "daemon", "qwen3-14b-q4")
	if err != nil || p == nil {
		t.Fatalf("the proposal did not survive the dead relay: %v, %v", p, err)
	}
	if _, err := led.DecideProposal(ctx,
		"daemon", "qwen3-14b-q4", ledger.ProposalApproved, "", "", time.Now(),
	); err != nil {
		t.Fatalf("the queued draft is not approvable: %v", err)
	}
}

// TestFounderMailOff pins the off shape: no inbox configured, the
// doorbell is nil and the intake queues exactly as before — no
// send, no panic.
func TestFounderMailOff(t *testing.T) {
	ctx := context.Background()
	if fm := founderMailOf(
		notifyCfg{}, "", "g", discardLogger(), newMailSenders(discardLogger()),
	); fm != nil {
		t.Fatalf("an empty inbox built a doorbell: %+v", fm)
	}
	nodes, led := laneFixtures(t)
	var fm *founderMail
	intake := proposalIntakeOf(nodes, led, discardLogger(), fm)
	intake("n_daemon", laneFrame())
	testutil.Poll(t, "the off-shape intake to queue the draft",
		5*time.Second, func() bool {
			p, err := led.PendingProposal(ctx, "daemon", "qwen3-14b-q4")
			return err == nil && p != nil
		})
}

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
		if err := (&c).validate(); err != nil {
			t.Errorf("validate(%+v) = %v, want nil", c, err)
		}
	}
}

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

func TestNotifyNote(t *testing.T) {
	if got := notifyNote(notifyCfg{}, "", true, true); got != "" {
		t.Errorf("an off doorbell claimed %q", got)
	}
	if got := notifyNote(
		notifyCfg{email: "founder@g.example"}, "", false, false,
	); got != "" {
		t.Errorf("a queueless doorbell claimed %q", got)
	}
	want := "founder mail: blessing notices to founder@g.example" +
		", verdict and cosign mail to members via 127.0.0.1:25"
	if got := notifyNote(
		notifyCfg{email: "founder@g.example"}, "", true, true,
	); got != want {
		t.Errorf("note = %q, want %q", got, want)
	}
	// The claims split by what they ride: the queue's blessing
	// and verdict, the surface's cosign — a hall with one and not
	// the other claims only what stands.
	want = "founder mail: blessing notices to founder@g.example" +
		", verdict mail to members via 127.0.0.1:25"
	if got := notifyNote(
		notifyCfg{email: "founder@g.example"}, "", true, false,
	); got != want {
		t.Errorf("note = %q, want %q", got, want)
	}
	want = "founder mail: cosign mail to members via 127.0.0.1:25"
	if got := notifyNote(
		notifyCfg{email: "founder@g.example"}, "", false, true,
	); got != want {
		t.Errorf("note = %q, want %q", got, want)
	}
	want = "founder mail: blessing notices to founder@g.example" +
		", verdict and cosign mail to members via relay:2525"
	if got := notifyNote(
		notifyCfg{email: "founder@g.example"}, "relay:2525", true, true,
	); got != want {
		t.Errorf("note = %q, want %q", got, want)
	}
}

// TestFounderMailDelisted pins the founder notice when a member
// pulls their own model (#473): the mail reaches the founder's
// inbox naming the member, the model, and the version, and a dead
// relay is one warn line, never a panic — the delist stands.
func TestFounderMailDelisted(t *testing.T) {
	s := serveScratch(t)
	fm := &founderMail{
		sender: &mail.SMTP{
			Addr: s.ln.Addr().String(), From: "hall@g.example",
		},
		to:      "founder@g.example",
		guild:   "testguild",
		log:     discardLogger(),
		senders: newMailSenders(discardLogger()),
	}
	fm.delisted("daemon", "qwen3-14b-q4", 3)

	msg := s.wait(t)
	if msg.from != "<hall@g.example>" ||
		msg.to != "<founder@g.example>" {
		t.Fatalf("envelope = %q → %q", msg.from, msg.to)
	}
	for _, want := range []string{
		"Subject: testguild: a member delisted qwen3-14b-q4",
		"To: founder@g.example",
		"member     daemon",
		"model      qwen3-14b-q4",
		"version    3",
	} {
		if !strings.Contains(msg.data, want) {
			t.Errorf("delist mail lacks %q:\n%s", want, msg.data)
		}
	}

	var sink lockedBuffer
	log := bufferLogger(&sink)
	fmDead := &founderMail{
		sender: &mail.SMTP{
			Addr: "127.0.0.1:1", From: "hall@g.example",
		},
		to:      "founder@g.example",
		guild:   "testguild",
		log:     log,
		senders: newMailSenders(log),
	}
	fmDead.delisted("daemon", "qwen3-14b-q4", 3)
	if !testutil.WaitUntil(5*time.Second, func() bool {
		return strings.Contains(sink.String(), "founder notice failed")
	}) {
		t.Fatalf("no warning line for the dead relay:\n%s", sink.String())
	}
}
