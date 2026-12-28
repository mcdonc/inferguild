package relay

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/protocol"
)

// A writer that fails every write, header and all.
type deadWriter struct{ header http.Header }

func (d *deadWriter) Header() http.Header { return d.header }
func (d *deadWriter) WriteHeader(int)     {}
func (d *deadWriter) Write([]byte) (int, error) {
	return 0, errors.New("client gone")
}

func newFaultRelay(t *testing.T) *Relay {
	t.Helper()
	ctx := context.Background()
	led, err := ledger.Open(ctx, t.TempDir()+"/ledger.db")
	if err != nil {
		t.Fatalf("ledger open: %v", err)
	}
	t.Cleanup(func() { led.Close() })
	if err := led.EnsureMember(ctx, "dev"); err != nil {
		t.Fatalf("ensure dev: %v", err)
	}
	h := hub.New(hub.Config{Tokens: map[string]string{"n_x": "tok"}})
	return New(Config{Hub: h, Ledger: led})
}

func TestMulClampBounds(t *testing.T) {
	if got := mulClamp(-1, 5); got != 0 {
		t.Fatalf("mulClamp(-1, 5) = %d, want 0", got)
	}
	if got := mulClamp(5, 0); got != 0 {
		t.Fatalf("mulClamp(5, 0) = %d, want 0", got)
	}
	if got := mulClamp(math.MaxInt64, 2); got != math.MaxInt64 {
		t.Fatalf("mulClamp overflow = %d, want MaxInt64", got)
	}
}

func TestCostPClamps(t *testing.T) {
	big := protocol.Price{InPer1k: math.MaxInt64, OutPer1k: math.MaxInt64}
	if got := costP(big, math.MaxInt64/2, math.MaxInt64/2); got != math.MaxInt64 {
		t.Fatalf("costP overflow = %d, want MaxInt64", got)
	}
	if got := costP(protocol.Price{}, 0, 0); got != 0 {
		t.Fatalf("costP of nothing = %d, want 0", got)
	}
}

func TestMaxZeroClampsNegatives(t *testing.T) {
	if got := maxZero(-1); got != 0 {
		t.Fatalf("maxZero(-1) = %d, want 0", got)
	}
}

func TestAdmissionRecordSkipsNonpositive(t *testing.T) {
	a := newAdmission(time.Now)
	a.record("n_x", "m-q4", 0, 1)
	a.record("n_x", "m-q4", 1, 0)
	if len(a.samples) != 0 {
		t.Fatal("a nonpositive sample was recorded")
	}
}

func TestStatusForCodes(t *testing.T) {
	const want = http.StatusServiceUnavailable
	if got := statusFor(protocol.CodeOverloaded); got != want {
		t.Fatalf("overloaded = %d, want 503", got)
	}
	if got := statusFor(protocol.CodeModelUnavailable); got != want {
		t.Fatalf("model unavailable = %d, want 503", got)
	}
	if got := statusFor("other"); got != http.StatusBadGateway {
		t.Fatalf("other = %d, want 502", got)
	}
}

func TestPrettyModelSkipsEmptySegments(t *testing.T) {
	if got := prettyModel("a--b"); got != "A  B" {
		t.Fatalf("prettyModel(a--b) = %q, want the empty segment skipped", got)
	}
}

func TestCatalogAdvertisedWithoutBilling(t *testing.T) {
	if !catalogAdvertised(nil, "m-q4", "d") {
		t.Fatal("a nil billing refused a model")
	}
}

func TestBenchOfNodeWithoutCapacity(t *testing.T) {
	if got := benchOf(hub.Node{}, "m-q4"); got != 0 {
		t.Fatalf("benchOf without capacity = %f, want 0", got)
	}
	if _, ok := nodeByID(nil, "n_x"); ok {
		t.Fatal("nodeByID found a node in nothing")
	}
}

func TestPromptCountsUnmarshalableContent(t *testing.T) {
	req := protocol.ChatRequest{Messages: []protocol.ChatMessage{{
		Role:    "user",
		Content: []byte("not json"),
	}}}
	n := (ApproxCounter{}).Prompt(req)
	if n <= 0 {
		t.Fatalf("prompt count = %d, want the raw fallback above zero", n)
	}
}

func TestMergeToolCalls(t *testing.T) {
	frags := []byte(`[
 {"index":0,"function":{"name":"f","arguments":"{\"x\":1"}},
 {"index":0,"id":"a","type":"function","function":{"arguments":",2"}},
 {"index":1,"id":"b","type":"function",
  "function":{"name":"g","arguments":"{}"}},
 "not a call"
]`)
	var raw []json.RawMessage
	if err := json.Unmarshal(frags, &raw); err != nil {
		t.Fatal(err)
	}
	merged := mergeToolCalls(raw)
	if len(merged) != 2 {
		t.Fatalf("merged %d calls, want 2: %s", len(merged), merged)
	}
	var second struct {
		ID       string          `json:"id"`
		Function json.RawMessage `json:"function"`
	}
	if err := json.Unmarshal(merged[0], &second); err != nil {
		t.Fatal(err)
	}
	if second.ID != "a" {
		t.Fatalf("first id = %q, want a", second.ID)
	}
	var fn struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	}
	if err := json.Unmarshal(second.Function, &fn); err != nil {
		t.Fatal(err)
	}
	if fn.Name != "f" || fn.Arguments != `{"x":1,2` {
		t.Fatalf("concat = %q %q, want f {\"x\":1,2", fn.Name, fn.Arguments)
	}
}

func TestMergeToolCallsPassesThroughNonCalls(t *testing.T) {
	raw := []json.RawMessage{[]byte("bad"), []byte("worse")}
	if got := mergeToolCalls(raw); len(got) != 2 {
		t.Fatalf("passthrough = %s, want both fragments", got)
	}
}

func TestConcatFunctionFaults(t *testing.T) {
	if _, ok := concatFunction([]byte("bad"), []byte("{}")); ok {
		t.Fatal("a bad first half concatenated")
	}
	if _, ok := concatFunction([]byte("{}"), []byte("bad")); ok {
		t.Fatal("a bad second half concatenated")
	}
}

func TestConcatFunctionFillsTheName(t *testing.T) {
	fn, ok := concatFunction(
		[]byte(`{"arguments":"1"}`),
		[]byte(`{"name":"f","arguments":"2"}`),
	)
	if !ok {
		t.Fatal("the halves did not concatenate")
	}
	if string(fn) != `{"arguments":"12","name":"f"}` {
		t.Fatalf("concat = %s", fn)
	}
}

func TestMustJSONFallsBackToNull(t *testing.T) {
	unserializable := map[string]any{"x": make(chan int)}
	if got := mustJSON(unserializable); string(got) != "null" {
		t.Fatalf("mustJSON = %s, want null", got)
	}
}

func TestWriteChunkRefusesUnmarshalable(t *testing.T) {
	r := newFaultRelay(t)
	err := r.writeChunk(&failAfterWriter{header: make(http.Header), ok: 2},
		sseChunk{Choices: []sseChoice{{Index: 0,
			Delta: sseDelta{ToolCalls: []json.RawMessage{[]byte("bad")}}}}})
	if err == nil {
		t.Fatal("an unmarshalable chunk reported success")
	}
}

func TestWriteRawFails(t *testing.T) {
	if err := writeRaw(&deadWriter{header: make(http.Header)}, "x"); err == nil {
		t.Fatal("a dead write reported success")
	}
}

func TestOpenStreamFailsOnTheFirstWrite(t *testing.T) {
	r := newFaultRelay(t)
	j := r.register("j_os", "n_x", "dev", "", "m-q4", "",
		newMeter(r.cfg.Count, 10, r.cfg.Now))
	if err := r.openStream(&deadWriter{header: make(http.Header)},
		&sseState{opened: false}, "chatcmpl-1", 1, "m-q4"); err == nil {
		t.Fatal("a dead write opened the stream")
	}
	_ = j
}

func TestStreamEventWriteFailures(t *testing.T) {
	r := newFaultRelay(t)
	j := r.register("j_se", "n_x", "dev", "", "m-q4", "",
		newMeter(r.cfg.Count, 10, r.cfg.Now))
	st := &sseState{}

	// The delta's open fails.
	out, done := r.streamEvent(&deadWriter{header: make(http.Header)},
		st, j, &protocol.StreamDelta{Job: "j_se", Text: "x"},
		"chatcmpl-1", 1, "m-q4")
	if out != outcomeClientGone || !done {
		t.Fatalf("delta outcome %v/%v, want clientGone/done", out, done)
	}

	// The done's open fails.
	st2 := &sseState{}
	out, done = r.streamEvent(&deadWriter{header: make(http.Header)},
		st2, j, &protocol.StreamDone{Job: "j_se", FinishReason: "stop"},
		"chatcmpl-1", 1, "m-q4")
	if out != outcomeClientGone || !done {
		t.Fatalf("done outcome %v/%v, want clientGone/done", out, done)
	}
}

func TestStreamEventToolCallAndUnknown(t *testing.T) {
	r := newFaultRelay(t)
	j := r.register("j_tc", "n_x", "dev", "", "m-q4", "",
		newMeter(r.cfg.Count, 10, r.cfg.Now))
	w := &failAfterWriter{header: make(http.Header), ok: 8}
	out, done := r.streamEvent(w, &sseState{}, j, &protocol.StreamDelta{
		Job: "j_tc", ToolCall: []byte(`{"index":0,"id":"a"}`),
	}, "chatcmpl-1", 1, "m-q4")
	if out != outcomeNone || done {
		t.Fatalf("tool call outcome %v/%v, want none/undone", out, done)
	}

	// An unknown message is a no-outcome frame.
	out, done = r.streamEvent(w, &sseState{}, j, &protocol.Welcome{},
		"chatcmpl-1", 1, "m-q4")
	if out != outcomeNone || done {
		t.Fatalf("unknown outcome %v/%v, want none/undone", out, done)
	}
}

func TestRenderStreamDeadlineAndDeadJob(t *testing.T) {
	ctx := context.Background()

	// A job past its deadline answers the timeout arm.
	r := newFaultRelay(t)
	r.cfg.JobTimeout = time.Nanosecond
	j := r.register("j_dl", "n_x", "dev", "", "m-q4", "",
		newMeter(r.cfg.Count, 10, r.cfg.Now))
	out := r.renderStream(ctx,
		&failAfterWriter{header: make(http.Header), ok: 8}, j,
		"chatcmpl-1", 1, "m-q4")
	if out != outcomeError {
		t.Fatalf("deadline outcome %v, want outcomeError", out)
	}

	// A killed job answers the dead arm.
	r2 := newFaultRelay(t)
	r2.cfg.JobTimeout = time.Hour
	j2 := r2.register("j_kd", "n_x", "dev", "", "m-q4", "",
		newMeter(r2.cfg.Count, 10, r2.cfg.Now))
	j2.kill("test kill")
	out = r2.renderStream(ctx,
		&failAfterWriter{header: make(http.Header), ok: 8}, j2,
		"chatcmpl-1", 1, "m-q4")
	if out != outcomeError {
		t.Fatalf("dead-job outcome %v, want outcomeError", out)
	}
}

func TestRenderStreamClientContextGone(t *testing.T) {
	r := newFaultRelay(t)
	r.cfg.JobTimeout = time.Hour
	ctx, cancel := context.WithCancel(context.Background())
	j := r.register("j_cg", "n_x", "dev", "", "m-q4", "",
		newMeter(r.cfg.Count, 10, r.cfg.Now))
	cancel()
	out := r.renderStream(ctx,
		&failAfterWriter{header: make(http.Header), ok: 8}, j,
		"chatcmpl-1", 1, "m-q4")
	if out != outcomeClientGone {
		t.Fatalf("canceled outcome %v, want clientGone", out)
	}
}

func TestRenderStreamEmptyFinishDefaultsToStop(t *testing.T) {
	r := newFaultRelay(t)
	j := r.register("j_fin", "n_x", "dev", "", "m-q4", "",
		newMeter(r.cfg.Count, 10, r.cfg.Now))
	j.ch <- &protocol.StreamDone{Job: "j_fin"}
	out := r.renderStream(context.Background(),
		&failAfterWriter{header: make(http.Header), ok: 8}, j,
		"chatcmpl-1", 1, "m-q4")
	if out != outcomeDone {
		t.Fatalf("finish outcome %v, want outcomeDone", out)
	}
}

func TestRenderBufferedEmptyFinishDefaultsToStop(t *testing.T) {
	r := newFaultRelay(t)
	j := r.register("j_bfin", "n_x", "dev", "", "m-q4", "",
		newMeter(r.cfg.Count, 10, r.cfg.Now))
	j.ch <- &protocol.StreamDelta{Job: "j_bfin", Text: "x"}
	j.ch <- &protocol.StreamDone{Job: "j_bfin"}
	out := r.renderBuffered(context.Background(),
		&failAfterWriter{header: make(http.Header), ok: 16}, j,
		"chatcmpl-1", 1, "m-q4")
	if out == outcomeClientGone {
		t.Fatal("the buffered render lost its client on a plain done")
	}
}

func TestRenderBufferedWaitFaults(t *testing.T) {
	ctx := context.Background()

	// A buffered job past its deadline answers the timeout arm.
	r := newFaultRelay(t)
	r.cfg.JobTimeout = time.Nanosecond
	j := r.register("j_bdl", "n_x", "dev", "", "m-q4", "",
		newMeter(r.cfg.Count, 10, r.cfg.Now))
	if out := r.renderBuffered(ctx,
		&failAfterWriter{header: make(http.Header), ok: 8}, j,
		"chatcmpl-1", 1, "m-q4"); out != outcomeError {
		t.Fatalf("deadline outcome %v, want outcomeError", out)
	}

	// A killed job answers the dead arm.
	r2 := newFaultRelay(t)
	r2.cfg.JobTimeout = time.Hour
	j2 := r2.register("j_bkd", "n_x", "dev", "", "m-q4", "",
		newMeter(r2.cfg.Count, 10, r2.cfg.Now))
	j2.kill("test kill")
	if out := r2.renderBuffered(ctx,
		&failAfterWriter{header: make(http.Header), ok: 8}, j2,
		"chatcmpl-1", 1, "m-q4"); out != outcomeError {
		t.Fatalf("dead-job outcome %v, want outcomeError", out)
	}

	// A client context gone mid-wait answers clientGone.
	r3 := newFaultRelay(t)
	r3.cfg.JobTimeout = time.Hour
	j3 := r3.register("j_bcg", "n_x", "dev", "", "m-q4", "",
		newMeter(r3.cfg.Count, 10, r3.cfg.Now))
	ctx3, cancel := context.WithCancel(ctx)
	cancel()
	if out := r3.renderBuffered(ctx3,
		&failAfterWriter{header: make(http.Header), ok: 8}, j3,
		"chatcmpl-1", 1, "m-q4"); out != outcomeClientGone {
		t.Fatalf("canceled outcome %v, want clientGone", out)
	}

	// A node's late reject answers the reject arm.
	r4 := newFaultRelay(t)
	r4.cfg.JobTimeout = time.Hour
	j4 := r4.register("j_brj", "n_x", "dev", "", "m-q4", "",
		newMeter(r4.cfg.Count, 10, r4.cfg.Now))
	j4.ch <- &protocol.JobReject{Job: "j_brj", Reason: "full"}
	if out := r4.renderBuffered(ctx,
		&failAfterWriter{header: make(http.Header), ok: 8}, j4,
		"chatcmpl-1", 1, "m-q4"); out != outcomeReject {
		t.Fatalf("reject outcome %v, want outcomeReject", out)
	}
}

func TestStreamDoneWriteFailures(t *testing.T) {
	r := newFaultRelay(t)
	// The done event's own chunk fails after the stream opened.
	j := r.register("j_dw", "n_x", "dev", "", "m-q4", "",
		newMeter(r.cfg.Count, 10, r.cfg.Now))
	out, done := r.streamEvent(
		&failAfterWriter{header: make(http.Header), ok: 1},
		&sseState{}, j,
		&protocol.StreamDone{Job: "j_dw", FinishReason: "stop"},
		"chatcmpl-1", 1, "m-q4")
	if out != outcomeClientGone || !done {
		t.Fatalf("done-chunk outcome %v/%v, want clientGone/done", out, done)
	}

	// The final [DONE] line fails after usage landed.
	j2 := r.register("j_dw2", "n_x", "dev", "", "m-q4", "",
		newMeter(r.cfg.Count, 10, r.cfg.Now))
	out, done = r.streamEvent(
		&failAfterWriter{header: make(http.Header), ok: 3},
		&sseState{}, j2,
		&protocol.StreamDone{Job: "j_dw2", FinishReason: "stop"},
		"chatcmpl-1", 1, "m-q4")
	if out != outcomeClientGone || !done {
		t.Fatalf("done-line outcome %v/%v, want clientGone/done", out, done)
	}
}
