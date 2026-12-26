package main

// The retry posture of the invite mail (#323): the sponsor's draft
// and cosign replies are not blocked by the retry budget — the
// send rides its own goroutine — and the log line moves with the
// send: "invite mailed" prints after the relay accepts, from the
// send's goroutine, not at the handler's return. The retry loop's
// mechanics (the 4xx retry, the 5xx stop, the budget's bound) are
// pinned in internal/mail; these tests pin the hall's half: the
// reply answers at once, and the success line rides the send.

import (
	"net/http"
	"net/textproto"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/mail"
)

// greylistSender is the relay's refusal in fake form: every send
// soft-rejects with the 4xx family — "try again later" — the shape
// that would outlive a handler that waited on it.
type greylistSender struct {
	mu    sync.Mutex
	calls int
}

func (g *greylistSender) Send(to, subject, body string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.calls++
	return &textproto.Error{Code: 450, Msg: "try again later"}
}

func (g *greylistSender) callCount() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.calls
}

// TestInviteMailRetryDoesNotBlockTheHandler pins the handler half
// of #323: a relay that soft-rejects holds the send, not the
// sponsor. The draft answers at once with its code, and the retry
// loop runs on its own goroutine inside the default budget — a
// handler that waited on the loop would take the whole budget,
// not this reply.
func TestInviteMailRetryDoesNotBlockTheHandler(t *testing.T) {
	grey := &greylistSender{}
	srv, _, memberTokens := inviteHall(
		t, strict(), "founder", grey, "founder",
	)
	// A synchronous deliver would hold this request for the whole
	// 15-minute budget, and the test would die at Go's timeout ten
	// minutes out — a hang, not a failure. The client's deadline
	// turns that regression into inviteDo's fast fatal.
	srv.Client().Timeout = 2 * time.Second
	start := time.Now()
	status, body := inviteDo(t, srv, memberTokens["founder"],
		http.MethodPost, "/invitations",
		`{"invitee":"cy","email":"cy@example.com","reason":"my brother"}`)
	elapsed := time.Since(start)
	if status != http.StatusCreated || !strings.Contains(body, `"code"`) {
		t.Fatalf("mint under a soft-rejecting relay: %d %s", status, body)
	}
	if elapsed > 2*time.Second {
		t.Errorf("the draft took %s; the retry budget blocked the reply",
			elapsed)
	}
	// The first attempt did fire: the send rides its own
	// goroutine, and the loop's first knock reaches the relay.
	deadline := time.Now().Add(5 * time.Second)
	for {
		if grey.callCount() >= 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the soft-rejecting relay was never contacted")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestInviteMailSuccessLineRidesTheSend pins the log line's new
// home (#323): the relay accepts, the send's goroutine reports
// "invite mailed" — the line prints after the outcome, and the
// handler never waited for it.
func TestInviteMailSuccessLineRidesTheSend(t *testing.T) {
	s := serveScratch(t)
	var sink lockedBuffer
	srv, _, memberTokens := inviteHallLog(
		t, strict(), "founder",
		&mail.SMTP{Addr: s.ln.Addr().String(), From: "hall@g.example"},
		bufferLogger(&sink), "founder",
	)
	status, body := inviteDo(t, srv, memberTokens["founder"],
		http.MethodPost, "/invitations",
		`{"invitee":"cy","email":"cy@example.com","reason":"my brother"}`)
	if status != http.StatusCreated {
		t.Fatalf("mint: %d %s", status, body)
	}
	msg := s.wait(t)
	if msg.to != "<cy@example.com>" {
		t.Fatalf("the relay accepted mail to %q", msg.to)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if strings.Contains(sink.String(), "invite mailed") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no success line after the relay accepted:\n%s",
				sink.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
}
