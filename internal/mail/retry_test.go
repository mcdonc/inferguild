package mail

// The retry budget's proofs (#323): a 4xx soft reject earns a
// retry on a fresh conversation, a 5xx refusal ends the loop at
// once, an exhausted budget ends it loud, and a real relay that
// greylists the first attempt accepts the second — the whole
// conversation restarted, the greylist record expired, the mail
// delivered. The fake senders pin the loop's mechanics; the
// scratch relay pins the conversation restart.

import (
	"bufio"
	"errors"
	"fmt"
	"net"
	"net/textproto"
	"strings"
	"sync"
	"testing"
	"time"
)

// softReject and hardReject are the two refusal families the
// classifier draws the line between: 450 is "try again later",
// 550 is "never mind".
var (
	softReject = &textproto.Error{Code: 450, Msg: "try again later"}
	hardReject = &textproto.Error{Code: 550, Msg: "no such user"}
)

// scriptedSender answers each attempt with the scripted reply for
// that attempt number. replies runs out by returning nil (the
// accepted send); repeat is what every attempt after that answers.
type scriptedSender struct {
	mu      sync.Mutex
	replies []error
	repeat  error
	calls   int
	lastTo  string
}

func (s *scriptedSender) Send(to, subject, body string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	s.lastTo = to
	n := s.calls
	if n <= len(s.replies) {
		return s.replies[n-1]
	}
	return s.repeat
}

func (s *scriptedSender) callCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

// fastRetry is the test's shrink of the default budget: the loop
// turns in milliseconds instead of minutes.
var fastRetry = RetryCfg{
	Budget:     500 * time.Millisecond,
	Backoff:    10 * time.Millisecond,
	MaxBackoff: 20 * time.Millisecond,
}

// TestSendWithRetryRetriesTemporary pins the greylist beat: the
// first attempt soft-rejects, the second is accepted, and the same
// mail rides both — the retry restarts the conversation, not a
// fragment of it.
func TestSendWithRetryRetriesTemporary(t *testing.T) {
	s := &scriptedSender{
		replies: []error{softReject},
		repeat:  nil,
	}
	err := SendWithRetry(
		s, "cy@example.com", "your invitation", "body", fastRetry,
	)
	if err != nil {
		t.Fatalf("SendWithRetry: %v", err)
	}
	if s.callCount() != 2 {
		t.Fatalf("%d attempts; want the refusal plus one retry",
			s.callCount())
	}
	if s.lastTo != "cy@example.com" {
		t.Errorf("retry went to %q; want the same recipient", s.lastTo)
	}
}

// TestSendWithRetryStopsAtPermanent pins the 5xx half: a policy
// reject or a dead address does not change on a second attempt, so
// the loop ends at the first refusal and hands the error back.
func TestSendWithRetryStopsAtPermanent(t *testing.T) {
	s := &scriptedSender{repeat: hardReject}
	err := SendWithRetry(
		s, "cy@example.com", "your invitation", "body", fastRetry,
	)
	if err == nil {
		t.Fatal("the permanent refusal was swallowed")
	}
	if !errors.Is(err, hardReject) {
		t.Errorf("err = %v; want the refusal itself", err)
	}
	if s.callCount() != 1 {
		t.Fatalf("%d attempts; want exactly one — no retry on 5xx",
			s.callCount())
	}
}

// TestSendWithRetryTransportFailureNoRetry pins the boundary: a
// failure that carries no reply code (a refused dial, a stall) is
// not the relay's verdict on the mail, and the loop passes it
// through at once.
func TestSendWithRetryTransportFailureNoRetry(t *testing.T) {
	blip := errors.New("mail: dial 127.0.0.1:25: connection refused")
	s := &scriptedSender{repeat: blip}
	err := SendWithRetry(
		s, "cy@example.com", "your invitation", "body", fastRetry,
	)
	if !errors.Is(err, blip) {
		t.Fatalf("err = %v; want the transport failure itself", err)
	}
	if s.callCount() != 1 {
		t.Fatalf("%d attempts; want exactly one", s.callCount())
	}
}

// TestSendWithRetryBudgetExhausted pins the bound: a relay that
// soft-rejects forever cannot hold the loop past the budget. The
// loop stops loud — the error names the budget — and the attempt
// count stays bounded by the window, not by the relay.
func TestSendWithRetryBudgetExhausted(t *testing.T) {
	s := &scriptedSender{repeat: softReject}
	err := SendWithRetry(
		s, "cy@example.com", "your invitation", "body", fastRetry,
	)
	if err == nil {
		t.Fatal("the exhausted budget was swallowed")
	}
	if !strings.Contains(err.Error(), "retry budget") {
		t.Errorf("err = %v; want the budget sentence", err)
	}
	if !errors.Is(err, softReject) {
		t.Errorf("err = %v; want the last refusal wrapped", err)
	}
	calls := s.callCount()
	if calls < 2 {
		t.Fatalf("%d attempts; the loop never retried", calls)
	}
	// The waits double from 10ms to a 20ms cap inside a 500ms
	// window: a generous ceiling catches a loop that forgot the
	// deadline without pinning the exact count.
	if calls > 60 {
		t.Fatalf("%d attempts in a 500ms budget; the bound leaked",
			calls)
	}
}

// TestTemporary pins the classifier's line: the 4xx family is
// temporary through the wrap Send puts on it; the 5xx family, a
// transport failure, and a codeless error are not.
func TestTemporary(t *testing.T) {
	wrapped := fmt.Errorf("mail: RCPT TO cy@example.com: %w", softReject)
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"450 greylist", softReject, true},
		{"451", &textproto.Error{Code: 451, Msg: "aborted"}, true},
		{"421 service", &textproto.Error{Code: 421, Msg: "bye"}, true},
		{"wrapped 450", wrapped, true},
		{"550", hardReject, false},
		{"500", &textproto.Error{Code: 500, Msg: "syntax"}, false},
		{"354", &textproto.Error{Code: 354, Msg: "go ahead"}, false},
		{"250", &textproto.Error{Code: 250, Msg: "ok"}, false},
		{"transport", errors.New("connection refused"), false},
		{"wrapped transport",
			fmt.Errorf("mail: dial: %w",
				errors.New("refused")), false},
		{"nil", nil, false},
	}
	for _, c := range cases {
		if got := temporary(c.err); got != c.want {
			t.Errorf("temporary(%s) = %v; want %v",
				c.name, got, c.want)
		}
	}
}

// TestSendWithRetryQuitPhaseNoRetry pins the loop's half of the
// duplicate-mail bound: the quit-phase marker is terminal whatever
// reply code it carries — the 421 inside it is a 4xx family reply,
// and a classifier that only read the code would retry the
// delivered mail.
func TestSendWithRetryQuitPhaseNoRetry(t *testing.T) {
	quitFail := fmt.Errorf("%w: %w", errQuitDelivered,
		&textproto.Error{Code: 421, Msg: "closing transmission channel"})
	s := &scriptedSender{repeat: quitFail}
	err := SendWithRetry(
		s, "cy@example.com", "your invitation", "body", fastRetry,
	)
	if !errors.Is(err, errQuitDelivered) {
		t.Fatalf("err = %v; want the quit-phase marker", err)
	}
	if s.callCount() != 1 {
		t.Fatalf("%d attempts; want exactly one — the mail was delivered",
			s.callCount())
	}
}

// greylistRelay is the scratch relay with a greylist habit: the
// first conversation's MAIL FROM earns a 450 soft reject and the
// connection closes; every conversation after it runs the full
// transaction and records the accepted message. It is the shape of
// the production refusal (#323): a new sender/IP/recipient combo
// soft-rejected, the retry minutes later accepted.
type greylistRelay struct {
	ln        net.Listener
	mails     chan string
	conns     chan struct{} // one token per accepted conversation
	quitReply string        // the QUIT reply; empty takes "221 bye"
}

// greylistOpts shapes the scratch MTA: greylistFirst soft-rejects
// the first conversation's MAIL FROM (the greylist habit), and
// quitReply is what every accepted session answers QUIT with.
type greylistOpts struct {
	greylistFirst bool
	quitReply     string
}

// serveGreylist listens on the loopback and greylists the first
// connection, then relays until the test ends.
func serveGreylist(t *testing.T) *greylistRelay {
	t.Helper()
	return serveGreylistOpts(t, greylistOpts{greylistFirst: true})
}

// serveGreylistOpts is serveGreylist with the MTA's habits shaped.
func serveGreylistOpts(t *testing.T, opts greylistOpts) *greylistRelay {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	g := &greylistRelay{
		ln:        ln,
		mails:     make(chan string, 4),
		conns:     make(chan struct{}, 4),
		quitReply: opts.quitReply,
	}
	first := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			greylist := false
			if opts.greylistFirst {
				select {
				case <-first:
				default:
					close(first)
					greylist = true
				}
			}
			if greylist {
				greylistOnce(conn)
				continue
			}
			g.serveOne(conn)
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		<-done
	})
	return g
}

// greylistOnce is the greylisted attempt: greet, answer EHLO, soft-
// reject MAIL FROM with the 4xx family's "try again later", and
// hang up — the session the production relay closed (#323).
func greylistOnce(conn net.Conn) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	r := bufio.NewReader(conn)
	w := bufio.NewWriter(conn)
	w.WriteString("220 greylist relay ready\r\n")
	w.Flush()
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		cmd := strings.ToUpper(strings.TrimRight(line, "\r\n"))
		switch {
		case strings.HasPrefix(cmd, "EHLO"),
			strings.HasPrefix(cmd, "HELO"):
			w.WriteString("250-greylist greets you\r\n250 OK\r\n")
			w.Flush()
		case strings.HasPrefix(cmd, "MAIL FROM:"):
			w.WriteString("450 4.7.1 try again later\r\n")
			w.Flush()
			return
		}
	}
}

// serveOne drives one accepted SMTP session and records the
// message body.
func (g *greylistRelay) serveOne(conn net.Conn) {
	defer func() {
		_ = conn.Close()
		g.conns <- struct{}{}
	}()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	r := bufio.NewReader(conn)
	w := bufio.NewWriter(conn)
	say := func(line string) {
		w.WriteString(line + "\r\n")
		w.Flush()
	}
	say("220 greylist relay ready")
	var body strings.Builder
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
				g.mails <- body.String()
				continue
			}
			body.WriteString(cmd + "\n")
			continue
		}
		switch {
		case strings.HasPrefix(strings.ToUpper(cmd), "EHLO"),
			strings.HasPrefix(strings.ToUpper(cmd), "HELO"):
			say("250-greylist greets you")
			say("250 OK")
		case strings.HasPrefix(strings.ToUpper(cmd), "MAIL FROM:"):
			say("250 ok")
		case strings.HasPrefix(strings.ToUpper(cmd), "RCPT TO:"):
			say("250 ok")
		case strings.HasPrefix(strings.ToUpper(cmd), "DATA"):
			say("354 go ahead")
			inData = true
		case strings.HasPrefix(strings.ToUpper(cmd), "QUIT"):
			quit := g.quitReply
			if quit == "" {
				quit = "221 bye"
			}
			say(quit)
			return
		default:
			say("250 ok")
		}
	}
}

// TestSendWithRetryAgainstGreylistRelay is the acceptance proof
// (#323): a relay that soft-rejects the first attempt with 4xx and
// accepts the second delivers the mail — the retry restarted the
// whole conversation (dial, EHLO, MAIL, RCPT, DATA), the greylist
// record had expired, and the relay took exactly two connections.
func TestSendWithRetryAgainstGreylistRelay(t *testing.T) {
	g := serveGreylist(t)
	sender := &SMTP{
		Addr: g.ln.Addr().String(), From: "hall@guild.example",
	}
	err := SendWithRetry(
		sender, "cy@example.com", "your invitation",
		"You are invited.\n",
		RetryCfg{
			Budget:     5 * time.Second,
			Backoff:    10 * time.Millisecond,
			MaxBackoff: 20 * time.Millisecond,
		},
	)
	if err != nil {
		t.Fatalf("SendWithRetry: %v", err)
	}
	// The token lands when the accepted session closes, which is
	// after the mail was recorded: wait for it first.
	select {
	case <-g.conns:
	case <-time.After(5 * time.Second):
		t.Fatal("no accepted conversation was recorded")
	}
	select {
	case msg := <-g.mails:
		if !strings.Contains(msg, "Subject: your invitation") ||
			!strings.Contains(msg, "You are invited.") {
			t.Errorf("the delivered mail lacks content:\n%s", msg)
		}
	default:
		t.Fatal("the delivered mail was never recorded")
	}
	select {
	case <-g.conns:
		t.Error("the relay took a third conversation; the retry " +
			"succeeded on the second")
	default:
	}
}

// TestSendWithRetryStopsAtQuitRefusal pins the duplicate-mail bound
// against the real sender: a relay that accepts the whole
// transaction and then answers QUIT with 421 — the closing reply
// RFC 5321 allows at shutdown — earns no retry. The mail was
// delivered; a second conversation would deliver it twice.
func TestSendWithRetryStopsAtQuitRefusal(t *testing.T) {
	g := serveGreylistOpts(t, greylistOpts{
		quitReply: "421 closing transmission channel",
	})
	sender := &SMTP{
		Addr: g.ln.Addr().String(), From: "hall@guild.example",
	}
	err := SendWithRetry(
		sender, "cy@example.com", "your invitation",
		"You are invited.\n", fastRetry,
	)
	if !errors.Is(err, errQuitDelivered) {
		t.Fatalf("err = %v; want the quit-phase marker", err)
	}
	select {
	case <-g.conns:
	case <-time.After(5 * time.Second):
		t.Fatal("no accepted conversation was recorded")
	}
	select {
	case <-g.mails:
	default:
		t.Fatal("the mail was never recorded; the premise failed")
	}
	select {
	case <-g.conns:
		t.Error("the relay took a second conversation; the delivered " +
			"mail would ride it twice")
	default:
	}
}
