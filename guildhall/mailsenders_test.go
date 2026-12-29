package main

// The mail senders' shutdown posture (#453): the join, the cancel
// path, and the refusal of a send that starts after the join
// closed. A send parked in its retry backoff wakes when the
// shutdown cancels, and the join completes at once; a send that
// cannot be interrupted — one inside its SMTP conversation —
// holds the join past the cap and gets one warn line naming it.
// The hall's tests pin the wiring: the doorbell's send rides
// mailSenders.start here, and the boot test drives the shutdown's
// join itself.

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/mail"
	"github.com/mcdonc/inferguild/protocol"
)

// blockingSender holds every Send until the test releases it: the
// conversation never ends, and the context bounds the waits
// between attempts, not the attempt — this is the send the cancel
// cannot wake.
type blockingSender struct {
	release chan struct{}
}

func (b *blockingSender) Send(to, subject, body string) error {
	<-b.release
	return nil
}

// TestMailSendersJoinWakesTheBackoff pins the cancel path at the
// hall's wiring: the doorbell's send parks in its first 30s
// backoff after a soft reject, the shutdown's cancel wakes it, and
// the join completes at once — the send's own failure line prints
// before the join returns. A send that ignored the cancel would
// park the join until the cap, and this test would see the elapsed
// time reach the cap.
func TestMailSendersJoinWakesTheBackoff(t *testing.T) {
	var sink lockedBuffer
	log := bufferLogger(&sink)
	ms := newMailSenders(log)
	grey := &greylistSender{}
	fm := &founderMail{
		sender: grey, to: "founder@g.example", guild: "testguild",
		log: log, senders: ms,
	}
	fm.proposed("ada", "n_ada", &protocol.ModelPropose{Model: "m-x"})
	// Wait for the first knock: the send is now parked in its
	// 30s backoff, the shape the shutdown must wake.
	deadline := time.Now().Add(5 * time.Second)
	for grey.callCount() < 1 {
		if time.Now().After(deadline) {
			t.Fatal("the soft-rejecting relay was never contacted")
		}
		time.Sleep(5 * time.Millisecond)
	}
	start := time.Now()
	ms.stop(5 * time.Second)
	if elapsed := time.Since(start); elapsed >= 5*time.Second {
		t.Fatalf("the join waited out the cap (%s) — the parked "+
			"backoff never woke on the cancel", elapsed)
	}
	if !strings.Contains(sink.String(), "retry interrupted") {
		t.Fatalf("no interrupted outcome line:\n%s", sink.String())
	}
}

// TestMailSendersJoinCapNamesWhatIsStillInFlight pins the cap
// path: a send inside its SMTP conversation cannot be woken by the
// cancel, the join gives up at the cap, and one warn line names
// the send still in flight. start counted the send before it
// returned, so the cap below finds it in flight regardless of the
// goroutine's scheduling.
func TestMailSendersJoinCapNamesWhatIsStillInFlight(t *testing.T) {
	var sink lockedBuffer
	log := bufferLogger(&sink)
	ms := newMailSenders(log)
	blocking := &blockingSender{release: make(chan struct{})}
	t.Cleanup(func() { close(blocking.release) })
	ms.start("verdict mail", func(ctx context.Context) {
		_ = mail.SendWithRetry(
			ctx, blocking, "cy@example.com", "s", "b", mail.RetryCfg{},
		)
	})
	ms.stop(200 * time.Millisecond)
	if !strings.Contains(sink.String(), "verdict mail (1)") {
		t.Fatalf("the cap line does not name the send still in flight:\n%s",
			sink.String())
	}
}

// TestMailSendersRefuseAfterStop pins the refusal: a handler that
// outlived the HTTP shutdown's cap can still reach the send doors
// after the join closed. The senders refuse the send instead of
// starting an unjoined goroutine — the WaitGroup's own rule forbids
// a positive-delta Add racing the Wait at a zero counter — and the
// refusal logs one line.
func TestMailSendersRefuseAfterStop(t *testing.T) {
	var sink lockedBuffer
	log := bufferLogger(&sink)
	ms := newMailSenders(log)
	ms.stop(5 * time.Second)
	run := make(chan struct{}, 1)
	ms.start("verdict mail", func(ctx context.Context) {
		run <- struct{}{}
	})
	// A refused start spawns no goroutine, so the flag never
	// fires; a regression that starts it anyway fires within a
	// hair of the start.
	deadline := time.Now().Add(250 * time.Millisecond)
	for {
		select {
		case <-run:
			t.Fatal("a send started after the join closed ran unjoined")
		default:
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !strings.Contains(sink.String(), "refused") {
		t.Fatalf("no refusal line for the send started after stop:\n%s",
			sink.String())
	}
}
