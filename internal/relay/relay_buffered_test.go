package relay_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/relay"
	"github.com/mcdonc/inferguild/protocol"
)

// TestBufferedResponseBound pins the buffered path's byte budget: a
// node that emits past maxBufferedResponse on a stream:false request
// fails the job instead of growing guildhall memory without limit.
func TestBufferedResponseBound(t *testing.T) {
	led := openTestLedger(t)
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.JobTimeout = 5 * time.Second
		cfg.Ledger = led
	})
	n := dialFakeNode(t, srv, "n_a")
	n.advertise(protocol.NodeStateActive, "m-q4", 1)
	waitActive(t, h, "n_a")
	gotCancel := make(chan string, 1)
	jobIDs := make(chan string, 1)
	go func() {
		for {
			m := n.recvMaybe(5 * time.Second)
			if m == nil {
				return
			}
			switch ev := m.(type) {
			case *protocol.JobStart:
				// 100 KiB per delta (under the hub's 1 MiB frame
				// limit), 100 deltas: 10 MiB total, past the 8 MiB
				// buffered-response budget, well under the 128-event
				// relay queue.
				jobIDs <- ev.Job
				chunk := strings.Repeat("x", 100<<10)
				for i := 0; i < 100; i++ {
					n.send(&protocol.StreamDelta{Job: ev.Job, Text: chunk})
				}
			case *protocol.JobCancel:
				gotCancel <- ev.Job
				return
			}
		}
	}()

	resp := postChat(t, srv, chatBody("m-q4", "hi", false))
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status %d, want 502 (response_too_large)", resp.StatusCode)
	}
	var body struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&body)
	if body.Error.Code != "response_too_large" {
		t.Fatalf("error code %q", body.Error.Code)
	}
	select {
	case <-gotCancel:
	case <-time.After(2 * time.Second):
		t.Fatal("oversized job was never cancelled at the node")
	}

	// #33: the overflow path leaves a row — bytes were generated, but
	// the client received nothing: output zero, no report.
	row := waitMetered(t, led, <-jobIDs)
	if row.Prompt <= 0 || row.Output != 0 || row.NodePrompt != nil {
		t.Fatalf(
			"overflow row %+v, want prompt counted, output 0, no report",
			row,
		)
	}
}

// TestBufferedResponseBoundTools pins the byte budget against the
// bypass the delta review found: tool-call fragments accumulate
// alongside text, so a tools-only flood must trip the same budget.
func TestBufferedResponseBoundTools(t *testing.T) {
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.JobTimeout = 5 * time.Second
	})
	n := dialFakeNode(t, srv, "n_a")
	n.advertise(protocol.NodeStateActive, "m-q4", 1)
	waitActive(t, h, "n_a")
	gotCancel := make(chan string, 1)
	go func() {
		for {
			m := n.recvMaybe(5 * time.Second)
			if m == nil {
				return
			}
			switch ev := m.(type) {
			case *protocol.JobStart:
				// 100 KiB tool fragments (under the hub's frame
				// limit), no text at all: 100 fragments = ~10 MiB.
				// Valid JSON — a string literal the size of the rest.
				frag := json.RawMessage(`"` + strings.Repeat("x", 100<<10) + `"`)
				for i := 0; i < 100; i++ {
					n.send(&protocol.StreamDelta{Job: ev.Job, ToolCall: frag})
				}
			case *protocol.JobCancel:
				gotCancel <- ev.Job
				return
			}
		}
	}()

	resp := postChat(t, srv, chatBody("m-q4", "hi", false))
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status %d, want 502 (response_too_large)", resp.StatusCode)
	}
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&body)
	if body.Error.Code != "response_too_large" {
		t.Fatalf(
			"error code %q — the tools bypass tripped no budget",
			body.Error.Code,
		)
	}
	select {
	case <-gotCancel:
	case <-time.After(2 * time.Second):
		t.Fatal("oversized job was never cancelled at the node")
	}
}

// TestPreStreamErrorGetsRealStatus pins the other half of the error
// split: a stream.error that arrives before any output is answered
// with a real HTTP status, not an error event inside a 200 — the
// path a client's error handling actually distinguishes.
func TestPreStreamErrorGetsRealStatus(t *testing.T) {
	h, srv := startRelay(t, nil)
	n := dialFakeNode(t, srv, "n_a")
	n.advertise(protocol.NodeStateActive, "m-q4", 1)
	waitActive(t, h, "n_a")
	go func() {
		for {
			m := n.recvMaybe(2 * time.Second)
			if m == nil {
				return
			}
			if job, ok := m.(*protocol.JobStart); ok {
				n.send(&protocol.StreamError{
					Job: job.Job, Code: protocol.CodeEngineError, Message: "engine exploded",
				})
			}
		}
	}()

	resp := postChat(t, srv, chatBody("m-q4", "hi", true))
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status %d, want 502 before any stream bytes", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct == "text/event-stream" {
		t.Fatal("SSE began — the pre-stream error must be a plain HTTP error")
	}
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&body)
	if body.Error.Code != protocol.CodeEngineError {
		t.Fatalf("error code %q", body.Error.Code)
	}
}
