package relay_test

import (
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
func wantNoSpendEntry(t *testing.T, s *ledger.Store, job string) {
	t.Helper()
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		es, err := s.Entries()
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

// TestEngineRefusedJobBillsNothing pins #214's billing decision: a
// job the engine refused before generating — stream.error with no
// delta delivered — writes its metering row (audit) but posts no
// spend entry. The engine never tokenized the prompt; the row's
// prompt figure is the gateway's estimate of work that never ran,
// and a request that never ran costs nothing, per attempt, however
// the client retries it.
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

// TestEngineRefusedBufferedBillsNothing is the buffered half of #214's
// decision: stream:false changes the rendering, not the billing — a
// refusal that delivered nothing posts no entry, and the row stands
// as the job's audit record.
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

// TestNodeDeathBeforeFirstDeltaBillsNothing pins the zero-billing
// side of #214's decision on a path distinct from the engine refusal:
// a node that dies before delivering a single delta never had the
// engine tokenize the prompt, so the job bills zero — where the old
// unconditional post would have charged the prompt estimate. The row
// still stands for audit.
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
				n.close() // die before delivering anything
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

// TestCompletedEmptyAnswerBillsThePrompt pins the other side of #214's
// decision: a job that completed (stream.done) with an empty answer
// still bills the prompt — the engine prefilled and processed it,
// even though it returned no output. This is the branch the
// refused-job tests do not cover, and the one a future refactor could
// silently flip to zero.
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
				// Complete with no deltas at all: an empty answer.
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
	// The prompt is billed: the engine processed it.
	es := waitEntries(t, led, 1)
	wantPrompt, _ := wantCounts(t, body)
	wantSpendEntry(t, es[0], "dev", "dev", row.Job, "n_a", "m-q4",
		groatsFor(wantPrompt, 250))
}
