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

// TestMeterTerminalWritesOnce pins the store-facing half of #214's
// exactly-once guarantee: the metering funnel posts its row and
// spend entry once per job, and a further call to the funnel —
// however it arrives — is a no-op, so the store's UNIQUE keys never
// fire and the log stays clean for a double that changed nothing.
// (That the render loop only ever calls the funnel once per job is
// a code-trace property, not one this test exercises; this pins what
// the store sees.) The job delivers output so the test pins both
// writes: the row and the entry.
func TestMeterTerminalWritesOnce(t *testing.T) {
	led, err := ledger.Open(filepath.Join(t.TempDir(), "ledger.db"))
	if err != nil {
		t.Fatalf("ledger open: %v", err)
	}
	defer led.Close()
	if err := led.EnsureMember("dev"); err != nil {
		t.Fatalf("ensure dev: %v", err)
	}
	h := hub.New(hub.Config{Tokens: map[string]string{"n_x": "tok"}})
	r := New(Config{Hub: h, Ledger: led, Billing: &Billing{
		RateDefault: 250, FloorDefault: -100, MaxTokens: 12,
	}})
	j := r.register(
		"j_once", "n_x", "dev", "", "m-q4", "",
		newMeter(r.cfg.Count, 100, r.cfg.Now),
	)
	// Delivered output, so the job bills — the guard test pins the
	// row and the entry, not one without the other.
	j.meter.deliver(&protocol.StreamDelta{Job: "j_once", Text: "delivered"})

	r.meterTerminal(j, nil) // the first terminal path
	r.meterTerminal(j, nil) // a duplicate — must be a no-op
	r.meterTerminal(j, nil) // and a third, for good measure

	row, err := led.Metered("j_once")
	if err != nil || row == nil {
		t.Fatalf("row = %v, %v — the funnel must still leave exactly one",
			row, err)
	}
	if row.Prompt != 100 || row.Output != 3 {
		t.Fatalf("row counts %d/%d, want 100/3 — the delivered delta "+
			"(9 bytes at one token per four) is metered once",
			row.Prompt, row.Output)
	}
	es, err := led.Entries()
	if err != nil {
		t.Fatalf("entries: %v", err)
	}
	spends := 0
	for _, e := range es {
		if e.Job == "j_once" && e.Kind == "spend" {
			spends++
		}
	}
	if spends != 1 {
		t.Fatalf("journal holds %d spend entries for j_once, want exactly one — "+
			"a duplicate terminal path posts nothing", spends)
	}
}

// TestNewSeedsSeqFromLedger pins #214's root cause: the ledger
// outlives the process, the relay's id counter does not. A relay
// built over a ledger that already carries job rows seeds its
// counter above the largest persisted job number, so a restarted
// process never re-mints a job id a previous process recorded —
// those re-mints are refused by the row's primary key and the
// journal's per-job index, the UNIQUE errors #214 reports.
func TestNewSeedsSeqFromLedger(t *testing.T) {
	led, err := ledger.Open(filepath.Join(t.TempDir(), "ledger.db"))
	if err != nil {
		t.Fatalf("ledger open: %v", err)
	}
	defer led.Close()
	if err := led.EnsureMember("dev"); err != nil {
		t.Fatalf("ensure dev: %v", err)
	}
	// A previous process recorded j_42 — a row and its entry.
	if err := led.InsertMetered(ledger.Metered{
		Job: "j_42", Member: "dev", Node: "n_x", Model: "m-q4",
		Prompt: 10, Output: 2,
	}); err != nil {
		t.Fatalf("insert metered: %v", err)
	}
	if _, err := led.Append(ledger.Entry{
		Debit: "dev", Credit: "dev", Groats: 5, Kind: "spend", Job: "j_42",
	}); err != nil {
		t.Fatalf("append: %v", err)
	}
	h := hub.New(hub.Config{Tokens: map[string]string{"n_x": "tok"}})
	r := New(Config{Hub: h, Ledger: led})
	if got := r.seq.Load(); got != 42 {
		t.Fatalf("seq = %d, want 42 — the counter must be seeded from the "+
			"ledger's max persisted job number", got)
	}
	// An empty ledger leaves the counter at zero — the fresh-guild
	// shape, unchanged.
	empty, err := ledger.Open(filepath.Join(t.TempDir(), "fresh.db"))
	if err != nil {
		t.Fatalf("fresh open: %v", err)
	}
	defer empty.Close()
	r2 := New(Config{Hub: hub.New(hub.Config{}), Ledger: empty})
	if got := r2.seq.Load(); got != 0 {
		t.Fatalf("seq = %d on an empty ledger, want 0", got)
	}
}
