package mail

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"net/textproto"
	"strings"
	"sync"
	"testing"
	"time"
)

var (
	softReject = &textproto.Error{Code: 450, Msg: "try again later"}
	hardReject = &textproto.Error{Code: 550, Msg: "no such user"}
)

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

// cancelOnFirstSender answers with a temporary refusal and cancels
// the captured ctx on its first call — a shutdown landing while the
// first attempt is in flight, so the loop reaches the backoff wait
// with the ctx already done.
type cancelOnFirstSender struct {
	cancel context.CancelFunc
	calls  int
}

func (s *cancelOnFirstSender) Send(_, _, _ string) error {
	s.calls++
	s.cancel()
	return softReject
}

func TestSendWithRetryCancelledInterruptsBackoff(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := &cancelOnFirstSender{cancel: cancel}
	// The backoff is long enough that a loop ignoring the ctx would
	// answer with the budget sentence after another attempt, not the
	// cancellation; the select must cut the wait short instead.
	err := SendWithRetry(ctx, s, "cy@example.com", "your invitation",
		"body", RetryCfg{
			Budget:     2 * time.Second,
			Backoff:    1 * time.Second,
			MaxBackoff: 1 * time.Second,
		})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v; want the cancellation wrapped", err)
	}
	if s.calls != 1 {
		t.Fatalf("%d attempts; want exactly one — the wait was cut short",
			s.calls)
	}
}

var fastRetry = RetryCfg{
	Budget:     500 * time.Millisecond,
	Backoff:    10 * time.Millisecond,
	MaxBackoff: 20 * time.Millisecond,
}

func TestSendWithRetryRetriesTemporary(t *testing.T) {
	s := &scriptedSender{
		replies: []error{softReject},
		repeat:  nil,
	}
	err := SendWithRetry(context.Background(),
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

func TestSendWithRetryStopsAtPermanent(t *testing.T) {
	s := &scriptedSender{repeat: hardReject}
	err := SendWithRetry(context.Background(),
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

func TestSendWithRetryTransportFailureNoRetry(t *testing.T) {
	blip := errors.New("mail: dial 127.0.0.1:25: connection refused")
	s := &scriptedSender{repeat: blip}
	err := SendWithRetry(context.Background(),
		s, "cy@example.com", "your invitation", "body", fastRetry,
	)
	if !errors.Is(err, blip) {
		t.Fatalf("err = %v; want the transport failure itself", err)
	}
	if s.callCount() != 1 {
		t.Fatalf("%d attempts; want exactly one", s.callCount())
	}
}

func TestSendWithRetryBudgetExhausted(t *testing.T) {
	s := &scriptedSender{repeat: softReject}
	err := SendWithRetry(context.Background(),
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

func TestSendWithRetryQuitPhaseNoRetry(t *testing.T) {
	quitFail := fmt.Errorf("%w: %w", errQuitDelivered,
		&textproto.Error{Code: 421, Msg: "closing transmission channel"})
	s := &scriptedSender{repeat: quitFail}
	err := SendWithRetry(context.Background(),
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

type greylistRelay struct {
	ln        net.Listener
	mails     chan string
	conns     chan struct{}
	quitReply string
}

type greylistOpts struct {
	greylistFirst bool
	quitReply     string
}

func serveGreylist(t *testing.T) *greylistRelay {
	t.Helper()
	return serveGreylistOpts(t, greylistOpts{greylistFirst: true})
}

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
	_, _ = w.WriteString("220 greylist relay ready\r\n")
	_ = w.Flush()
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		cmd := strings.ToUpper(strings.TrimRight(line, "\r\n"))
		switch {
		case strings.HasPrefix(cmd, "EHLO"),
			strings.HasPrefix(cmd, "HELO"):
			_, _ = w.WriteString("250-greylist greets you\r\n250 OK\r\n")
			_ = w.Flush()
		case strings.HasPrefix(cmd, "MAIL FROM:"):
			_, _ = w.WriteString("450 4.7.1 try again later\r\n")
			_ = w.Flush()
			return
		}
	}
}

func (g *greylistRelay) serveOne(conn net.Conn) {
	defer func() {
		_ = conn.Close()
		g.conns <- struct{}{}
	}()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	r := bufio.NewReader(conn)
	w := bufio.NewWriter(conn)
	say := func(line string) {
		_, _ = w.WriteString(line + "\r\n")
		_ = w.Flush()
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

func TestSendWithRetryAgainstGreylistRelay(t *testing.T) {
	g := serveGreylist(t)
	sender := &SMTP{
		Addr: g.ln.Addr().String(), From: "hall@guild.example",
	}
	err := SendWithRetry(context.Background(),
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

func TestSendWithRetryStopsAtQuitRefusal(t *testing.T) {
	g := serveGreylistOpts(t, greylistOpts{
		quitReply: "421 closing transmission channel",
	})
	sender := &SMTP{
		Addr: g.ln.Addr().String(), From: "hall@guild.example",
	}
	err := SendWithRetry(context.Background(),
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

// scratch 4xx at RCPT: a temporary refusal the retry loop works on.
func serveTemporarilyRefusingScratch(t *testing.T) *scratch {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	s := &scratch{ln: ln}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			func() {
				defer func() { _ = conn.Close() }()
				_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
				r := bufio.NewReader(conn)
				w := bufio.NewWriter(conn)
				say := func(line string) {
					_, _ = w.WriteString(line + "\r\n")
					_ = w.Flush()
				}
				say("220 busy relay ready")
				for {
					line, err := r.ReadString('\n')
					if err != nil {
						return
					}
					cmd := strings.ToUpper(strings.TrimRight(line, "\r\n"))
					switch {
					case strings.HasPrefix(cmd, "EHLO"),
						strings.HasPrefix(cmd, "HELO"):
						say("250 OK")
					case strings.HasPrefix(cmd, "RCPT TO:"):
						say("451 come back later")
					default:
						say("250 OK")
					}
				}
			}()
		}
	}()
	t.Cleanup(func() { _ = ln.Close() })
	return s
}

func TestRetryClampsAWildBackoff(t *testing.T) {
	s := serveTemporarilyRefusingScratch(t)
	sender := &SMTP{
		Addr: s.ln.Addr().String(), From: "hall@guild.example",
	}
	send := func(cfg RetryCfg) error {
		return SendWithRetry(
			context.Background(), sender, "cy@example.com", "s", "b", cfg,
		)
	}
	// A first wait past the cap clamps immediately.
	err := send(RetryCfg{
		Backoff:    1 << 62,
		MaxBackoff: time.Millisecond,
		Budget:     10 * time.Millisecond,
	})
	if err == nil || !strings.Contains(err.Error(), "retry budget") {
		t.Fatalf("capped retry = %v, want the budget refusal", err)
	}
	// A wait just under the cap doubles past the integer ceiling
	// and wraps: the doubling clamps instead.
	err = send(RetryCfg{
		Backoff:    1<<62 - 1,
		MaxBackoff: 1 << 62,
		Budget:     10 * time.Millisecond,
	})
	if err == nil || !strings.Contains(err.Error(), "retry budget") {
		t.Fatalf("wrapped retry = %v, want the budget refusal", err)
	}
}
