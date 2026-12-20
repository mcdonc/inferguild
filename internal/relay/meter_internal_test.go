package relay

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/protocol"
)

// failingWriter is an http.ResponseWriter whose body writes fail —
// the client-gone shape, without a socket.
type failingWriter struct{ header http.Header }

func (f *failingWriter) Header() http.Header { return f.header }

func (f *failingWriter) Write(
	[]byte,
) (int, error) {
	return 0, errors.New("client gone")
}
func (f *failingWriter) WriteHeader(int) {}

// TestMeterFragmentationDoesNotInflate pins the count's structural
// defense (#33 review, F3): the meter accumulates delivered bytes and
// rounds once, so a node cannot inflate its measured output by
// fragmenting one-byte deltas — each would round up on its own, a
// 4× lever on what the client is billed and the node paid.
func TestMeterFragmentationDoesNotInflate(t *testing.T) {
	whole := newMeter(ApproxCounter{}, 0, time.Now)
	whole.deliver(&protocol.StreamDelta{Text: strings.Repeat("x", 1<<20)})
	fragged := newMeter(ApproxCounter{}, 0, time.Now)
	for i := 0; i < 1<<20; i++ {
		fragged.deliver(&protocol.StreamDelta{Text: "x"})
	}
	if got, want := fragged.outputTokens(), whole.outputTokens(); got != want {
		t.Fatalf(
			"fragmentation inflated the count: %d tokens vs %d — the meter must "+
				"round the byte total once, never per delta",
			got,
			want,
		)
	}
}

// TestBufferedDoneWriteFailureMetersNothing pins the buffered done
// path's commit rule (#33 review, F2): the staged bytes commit only
// when the body write succeeds. A failed write delivered nothing,
// so the row keeps the prompt, zero output — and the report that
// did arrive (F4: reports are audit data, even on an abandoned job).
func TestBufferedDoneWriteFailureMetersNothing(t *testing.T) {
	led, err := ledger.Open(filepath.Join(t.TempDir(), "ledger.db"))
	if err != nil {
		t.Fatalf("ledger open: %v", err)
	}
	defer led.Close()
	if err := led.EnsureMember("dev"); err != nil {
		t.Fatalf("ensure dev: %v", err)
	}
	h := hub.New(hub.Config{Tokens: map[string]string{"n_x": "tok"}})
	r := New(Config{Hub: h, Ledger: led})
	j := r.register(
		"j_fail",
		"n_x",
		"dev",
		"",
		"m-q4",
		"",
		newMeter(r.cfg.Count, 10, r.cfg.Now),
	)
	j.ch <- &protocol.StreamDelta{Job: "j_fail",
		Text: "staged but never delivered"}
	j.ch <- &protocol.StreamDone{Job: "j_fail", FinishReason: "stop",
		UsageReport: protocol.UsageReport{PromptTokens: 91, OutputTokens: 40}}

	out := r.renderBuffered(context.Background(),
		&failingWriter{header: make(http.Header)}, j, "chatcmpl-1", 1, "m-q4")
	if out != outcomeClientGone {
		t.Fatalf("outcome %v, want outcomeClientGone", out)
	}
	row, err := led.Metered("j_fail")
	if err != nil || row == nil {
		t.Fatalf(
			"row = %v, %v — the failed write must still leave exactly one",
			row,
			err,
		)
	}
	if row.Prompt != 10 || row.Output != 0 {
		t.Fatalf(
			"row counts %d/%d, want 10/0 — staged bytes were never delivered",
			row.Prompt,
			row.Output,
		)
	}
	if row.NodePrompt == nil || *row.NodePrompt != 91 ||
		row.NodeOutput == nil ||
		*row.NodeOutput != 40 {
		t.Fatalf(
			"row report %v/%v, want the node's 91/40 kept for audit",
			row.NodePrompt,
			row.NodeOutput,
		)
	}
}

// failAfterWriter succeeds the first n body writes, then fails —
// the client that walks away at a chosen chunk, without a socket.
type failAfterWriter struct {
	header http.Header
	ok     int
}

func (f *failAfterWriter) Header() http.Header { return f.header }
func (f *failAfterWriter) WriteHeader(int)     {}
func (f *failAfterWriter) Write(b []byte) (int, error) {
	if f.ok <= 0 {
		return 0, errors.New("client gone")
	}
	f.ok--
	return len(b), nil
}

// TestStreamingDoneWriteFailureKeepsReport pins the streaming half
// of the report-retention rule (delta review, F4's uncovered side):
// a done whose usage chunk cannot be written still records the
// delivered output and the report that arrived — the client is
// gone, the audit pairing is not.
func TestStreamingDoneWriteFailureKeepsReport(t *testing.T) {
	led, err := ledger.Open(filepath.Join(t.TempDir(), "ledger.db"))
	if err != nil {
		t.Fatalf("ledger open: %v", err)
	}
	defer led.Close()
	if err := led.EnsureMember("dev"); err != nil {
		t.Fatalf("ensure dev: %v", err)
	}
	h := hub.New(hub.Config{Tokens: map[string]string{"n_x": "tok"}})
	r := New(Config{Hub: h, Ledger: led})
	j := r.register(
		"j_sf",
		"n_x",
		"dev",
		"",
		"m-q4",
		"",
		newMeter(r.cfg.Count, 10, r.cfg.Now),
	)
	j.ch <- &protocol.StreamDelta{Job: "j_sf", Text: "delivered"}
	j.ch <- &protocol.StreamDone{Job: "j_sf", FinishReason: "stop",
		UsageReport: protocol.UsageReport{PromptTokens: 91, OutputTokens: 40}}

	// Writes: role chunk, delta chunk, finish chunk succeed; the
	// usage chunk fails — the client walked away at the usage.
	w := &failAfterWriter{header: make(http.Header), ok: 3}
	out := r.renderStream(context.Background(), w, j, "chatcmpl-1", 1, "m-q4")
	if out != outcomeClientGone {
		t.Fatalf("outcome %v, want outcomeClientGone", out)
	}
	row, err := led.Metered("j_sf")
	if err != nil || row == nil {
		t.Fatalf(
			"row = %v, %v — the failed write must still leave exactly one",
			row,
			err,
		)
	}
	if row.Prompt != 10 || row.Output != 3 {
		t.Fatalf(
			"row counts %d/%d, want 10/3 — the delta was delivered (9 bytes at one "+
				"token per four)",
			row.Prompt,
			row.Output,
		)
	}
	if row.NodePrompt == nil || *row.NodePrompt != 91 ||
		row.NodeOutput == nil ||
		*row.NodeOutput != 40 {
		t.Fatalf(
			"row report %v/%v, want the node's 91/40 kept for audit",
			row.NodePrompt,
			row.NodeOutput,
		)
	}
}
