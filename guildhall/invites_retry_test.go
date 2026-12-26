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
	"io"
	"net"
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
//
// The server is a raw http.Server, not httptest: httptest's Close
// waits on active connections, and a synchronous deliver would
// block its handler for the whole retry budget — a cleanup that
// joined it would hang the test until Go's timeout, the very
// failure mode this test exists to catch. http.Server.Close
// force-closes the connections and returns; the blocked handler
// goroutine leaks, which the test binary shrugs off. The client's
// 2s deadline turns the synchronous regression into a fast
// failure: the request dies at 2s instead of the handler answering
// at the end of the budget.
func TestInviteMailRetryDoesNotBlockTheHandler(t *testing.T) {
	grey := &greylistSender{}
	mux, _, memberTokens := inviteMux(
		t, strict(), "founder", grey, discardLogger(), "founder",
	)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	client := &http.Client{Timeout: 2 * time.Second}
	req, err := http.NewRequest(http.MethodPost,
		"http://"+ln.Addr().String()+"/invitations",
		strings.NewReader(
			`{"invitee":"cy","email":"cy@example.com","reason":"my brother"}`,
		))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+memberTokens["founder"])
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("the draft did not answer within 2s — the retry "+
			"budget blocked the handler: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusCreated ||
		!strings.Contains(string(body), `"code"`) {
		t.Fatalf("mint under a soft-rejecting relay: %d %s",
			resp.StatusCode, body)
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
