package relay_test

import (
	"context"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/relay"
	"github.com/mcdonc/inferguild/protocol"
)

// --- #214: what a job that never ran bills ---
//
// The billing decision meterTerminal makes explicit: a job that never
// completed and delivered no output bills zero, while a job that
// completed — even to an empty answer — bills its prompt. These pin
// both sides across the terminal paths that reach that decision.
// wantNoSpendEntry asserts the journal never gains an entry for the
// job: the entry posts synchronously after the row, on the terminal
// call's own goroutine, so a poll window after the row lands is long
// enough to catch one if one is ever going to post.
// wantNoSpendEntry is the negative window: the absence of a spend
// entry is the assertion, so the test watches the full 500ms for a
// row that must never appear — a poll for the row's arrival would
// pass the instant the window ended without one.
func wantNoSpendEntry(t *testing.T, s *ledger.Store, job string) {
	ctx := context.Background()
	t.Helper()
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		es, err := s.Entries(ctx)
		if err != nil {
			t.Fatalf("entries: %v", err)
		}
		for _, e := range es {
			if e.Job == job {
				t.Fatalf("journal gained %+v for %s — a job that neither "+
					"completed nor delivered anything bills zero", e, job)
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestEngineRefusedJobBillsNothing(t *testing.T) {
	led := openTestLedger(t)
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Ledger = led
		cfg.Billing = &relay.Billing{
			RateDefault:  250,
			FloorDefault: -100,
			MaxTokens:    12,
		}
	})
	n := dialFakeNode(t, srv, "n_a")
	n.advertise(protocol.NodeStateActive, "m-q4", 1)
	waitActive(t, h, "n_a")

	jobIDs := make(chan string, 1)
	go func() {
		for {
			m := n.recvMaybe(2 * time.Second)
			if m == nil {
				return
			}
			if job, ok := m.(*protocol.JobStart); ok {
				jobIDs <- job.Job
				n.send(&protocol.StreamError{Job: job.Job,
					Code: protocol.CodeEngineError, Message: "req refused"})
			}
		}
	}()

	body := chatBody("m-q4", "hi", true)
	resp := postChat(t, srv, body)
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status %d — a pre-stream engine refusal is a 502",
			resp.StatusCode)
	}
	resp.Body.Close()

	job := <-jobIDs
	row := waitMetered(t, led, job)
	if row.Output != 0 {
		t.Fatalf("row output %d, want 0 — the refusal delivered nothing",
			row.Output)
	}
	if row.NodePrompt != nil || row.NodeOutput != nil {
		t.Fatalf("row report %v/%v, want nil — the refused job never reported",
			row.NodePrompt, row.NodeOutput)
	}
	wantNoSpendEntry(t, led, job)
}

func TestEngineRefusedBufferedBillsNothing(t *testing.T) {
	led := openTestLedger(t)
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Ledger = led
		cfg.Billing = &relay.Billing{
			RateDefault:  250,
			FloorDefault: -100,
			MaxTokens:    12,
		}
	})
	n := dialFakeNode(t, srv, "n_a")
	n.advertise(protocol.NodeStateActive, "m-q4", 1)
	waitActive(t, h, "n_a")

	jobIDs := make(chan string, 1)
	go func() {
		for {
			m := n.recvMaybe(2 * time.Second)
			if m == nil {
				return
			}
			if job, ok := m.(*protocol.JobStart); ok {
				jobIDs <- job.Job
				n.send(&protocol.StreamError{Job: job.Job,
					Code: protocol.CodeEngineError, Message: "req refused"})
			}
		}
	}()

	body := chatBody("m-q4", "hi", false)
	resp := postChat(t, srv, body)
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status %d — a pre-stream engine refusal is a 502",
			resp.StatusCode)
	}
	resp.Body.Close()

	job := <-jobIDs
	row := waitMetered(t, led, job)
	if row.Output != 0 {
		t.Fatalf("row output %d, want 0 — the refusal delivered nothing",
			row.Output)
	}
	wantNoSpendEntry(t, led, job)
}

func TestNodeDeathBeforeFirstDeltaBillsNothing(t *testing.T) {
	led := openTestLedger(t)
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Ledger = led
		cfg.Billing = &relay.Billing{
			RateDefault:  250,
			FloorDefault: -100,
			MaxTokens:    12,
		}
	})
	n := dialFakeNode(t, srv, "n_a")
	n.advertise(protocol.NodeStateActive, "m-q4", 1)
	waitActive(t, h, "n_a")

	jobIDs := make(chan string, 1)
	go func() {
		for {
			m := n.recvMaybe(2 * time.Second)
			if m == nil {
				return
			}
			if job, ok := m.(*protocol.JobStart); ok {
				jobIDs <- job.Job
				n.close()
				return
			}
		}
	}()

	body := chatBody("m-q4", "hi", true)
	resp := postChat(t, srv, body)
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status %d — a node that died pre-stream is a 502",
			resp.StatusCode)
	}
	resp.Body.Close()

	job := <-jobIDs
	row := waitMetered(t, led, job)
	if row.Output != 0 {
		t.Fatalf("row output %d, want 0 — the node died before any delta",
			row.Output)
	}
	wantNoSpendEntry(t, led, job)
}

func TestCompletedEmptyAnswerBillsThePrompt(t *testing.T) {
	led := openTestLedger(t)
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Ledger = led
		cfg.Billing = &relay.Billing{
			RateDefault:  250,
			FloorDefault: -100,
			MaxTokens:    12,
		}
	})
	n := dialFakeNode(t, srv, "n_a")
	n.advertise(protocol.NodeStateActive, "m-q4", 1)
	waitActive(t, h, "n_a")

	jobIDs := make(chan string, 1)
	go func() {
		for {
			m := n.recvMaybe(2 * time.Second)
			if m == nil {
				return
			}
			if job, ok := m.(*protocol.JobStart); ok {
				jobIDs <- job.Job

				n.send(&protocol.StreamDone{Job: job.Job, FinishReason: "stop"})
			}
		}
	}()

	body := chatBody("m-q4", "hi", true)
	resp := postChat(t, srv, body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d — a completed empty answer is a 200 stream",
			resp.StatusCode)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()

	job := <-jobIDs
	row := waitMetered(t, led, job)
	if row.Output != 0 {
		t.Fatalf("row output %d, want 0 — the answer was empty", row.Output)
	}

	es := waitEntries(t, led, 1)
	wantPrompt, _ := wantCounts(t, body)
	wantSpendEntry(t, es[0], "dev", "dev", row.Job, "m-q4",
		groatsFor(wantPrompt, 250))
}
