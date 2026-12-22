package protocol

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"reflect"
	"strings"
	"testing"
	"time"
)

// TestDecodeRegistry pins the wire-type → Go-type registry: every v1
// message type decodes to its concrete struct.
func TestDecodeRegistry(t *testing.T) {
	cases := []struct {
		wire string
		want Message
	}{
		{`{"type":"hello"}`, &Hello{}},
		{`{"type":"welcome"}`, &Welcome{}},
		{`{"type":"link.request"}`, &LinkRequest{}},
		{`{"type":"link.pending"}`, &LinkPending{}},
		{`{"type":"link.poll"}`, &LinkPoll{}},
		{`{"type":"link.granted"}`, &LinkGranted{}},
		{`{"type":"capacity"}`, &Capacity{}},
		{`{"type":"catalog.update"}`, &CatalogUpdate{}},
		{`{"type":"job.start"}`, &JobStart{}},
		{`{"type":"job.reject"}`, &JobReject{}},
		{`{"type":"job.cancel"}`, &JobCancel{}},
		{`{"type":"stream.delta"}`, &StreamDelta{}},
		{`{"type":"stream.done"}`, &StreamDone{}},
		{`{"type":"stream.error"}`, &StreamError{}},
		{`{"type":"error"}`, &Error{}},
	}
	for _, tc := range cases {
		m, err := Decode([]byte(tc.wire))
		if err != nil {
			t.Fatalf("%s: Decode: %v", tc.wire, err)
		}
		if reflect.TypeOf(m) != reflect.TypeOf(tc.want) {
			t.Fatalf("%s: decoded to %T, want %T", tc.wire, m, tc.want)
		}
	}
}

// TestDecodeDocExamplesBare decodes PROTOCOL.md examples exactly as
// printed — without the elided v/mid/ts envelope fields — proving the
// doc's literal frames parse.
func TestDecodeDocExamplesBare(t *testing.T) {
	m, err := Decode(
		[]byte(
			`{"type": "link.granted", "node_id": "n_7f3a", "token": "ntok_x"}`,
		),
	)
	if err != nil {
		t.Fatalf("link.granted: %v", err)
	}
	g, ok := m.(*LinkGranted)
	if !ok {
		t.Fatalf("link.granted: decoded to %T, want *LinkGranted", m)
	}
	if g.NodeID != "n_7f3a" || g.Token != "ntok_x" {
		t.Fatalf("link.granted: got %+v", *g)
	}

	m, err = Decode(
		[]byte(`{"type": "stream.delta", "job": "j_01H", "text": "Hello"}`),
	)
	if err != nil {
		t.Fatalf("stream.delta: %v", err)
	}
	d, ok := m.(*StreamDelta)
	if !ok {
		t.Fatalf("stream.delta: decoded to %T, want *StreamDelta", m)
	}
	if d.Job != "j_01H" || d.Text != "Hello" || d.Reasoning != "" ||
		d.ToolCall != nil {
		t.Fatalf("stream.delta: got %+v", *d)
	}

	// welcome and hello are printed with their envelopes in the doc —
	// decode those exactly as printed too.
	m, err = Decode([]byte(`{"v": 1, "type": "welcome", "mid": "m_02H",
	 "ts": "2026-12-20T12:00:00Z", "heartbeat_s": 10, "catalog_version": 14,
	 "server_time": "2026-12-20T12:00:00Z"}`))
	if err != nil {
		t.Fatalf("welcome: %v", err)
	}
	w, ok := m.(*Welcome)
	if !ok {
		t.Fatalf("welcome: decoded to %T, want *Welcome", m)
	}
	if w.HeartbeatS != 10 || w.CatalogVersion != 14 {
		t.Fatalf("welcome: got %+v", *w)
	}

	// capacity, link.pending, stream.done, stream.error as printed —
	// envelope fields elided by the doc.
	m, err = Decode([]byte(`{"type": "link.pending", "code": "ABCD-1234",
	 "url": "https://guildhall.example/link/ABCD-1234"}`))
	if err != nil {
		t.Fatalf("link.pending: %v", err)
	}
	lp, ok := m.(*LinkPending)
	if !ok || lp.Code != "ABCD-1234" {
		t.Fatalf("link.pending: got %T %+v", m, m)
	}

	m, err = Decode(
		[]byte(`{"type": "capacity", "mid": "m_03H", "state": "active",
	 "gpu": {"name": "AMD Radeon 7900 XTX", "backend": "vulkan",
	          "vram_total_mb": 24564, "vram_free_mb": 4100},
	 "bench": {"qwen3-14b-q4_tok_s": 31},
	 "models": [{"id": "qwen3-14b-q4", "digest": "sha256:9f2c", "slots_free": 2}],
	 "queue": {"depth": 1}, "tiers": ["open"]}`),
	)
	if err != nil {
		t.Fatalf("capacity: %v", err)
	}
	c, ok := m.(*Capacity)
	if !ok {
		t.Fatalf("capacity: decoded to %T, want *Capacity", m)
	}
	if c.State != NodeStateActive || c.GPU.Backend != "vulkan" ||
		c.Models[0].SlotsFree != 2 || c.Queue.Depth != 1 {
		t.Fatalf("capacity: got %+v", *c)
	}

	m, err = Decode(
		[]byte(`{"type": "stream.done", "job": "j_01H", "finish_reason": "stop",
	 "usage_report": {"prompt_tokens": 91, "output_tokens": 40}}`),
	)
	if err != nil {
		t.Fatalf("stream.done: %v", err)
	}
	sd, ok := m.(*StreamDone)
	if !ok {
		t.Fatalf("stream.done: decoded to %T, want *StreamDone", m)
	}
	if sd.FinishReason != "stop" || sd.UsageReport.OutputTokens != 40 {
		t.Fatalf("stream.done: got %+v", *sd)
	}

	m, err = Decode(
		[]byte(`{"type": "stream.error", "job": "j_01H", "code": "engine_error",
	 "message": "engine died"}`),
	)
	if err != nil {
		t.Fatalf("stream.error: %v", err)
	}
	se, ok := m.(*StreamError)
	if !ok {
		t.Fatalf("stream.error: decoded to %T, want *StreamError", m)
	}
	if se.Code != CodeEngineError {
		t.Fatalf("stream.error: got %+v", *se)
	}
}

// TestDecodeUnknownMessageType: an unregistered message type — §8's
// reserved model.load — decodes without error to *Unknown carrying the
// envelope. Receivers MUST ignore unknown message types; this pins
// that "ignore" is the default outcome, not an error path.
func TestDecodeUnknownMessageType(t *testing.T) {
	m, err := Decode([]byte(`{"v":1,"type":"model.load","mid":"m_1",
	                          "ts":"2026-12-20T12:00:00Z",
	                          "model":"qwen3-14b-q4"}`))
	if err != nil {
		t.Fatalf("Decode of an unknown message type errored: %v", err)
	}
	u, ok := m.(*Unknown)
	if !ok {
		t.Fatalf("decoded to %T, want *Unknown", m)
	}
	if u.Type != "model.load" || u.MID != "m_1" || u.V != 1 {
		t.Fatalf("envelope not preserved: %+v", u.Envelope)
	}
}

// TestDecodeIgnoresUnknownFields: a capacity advertisement carrying
// unknown fields — including every reserved §8 field name — decodes
// with all known fields intact. The ignore-unknown-fields rule is
// pinned here, not assumed from encoding/json. The gpu object also
// predates gpu.memory_model: absence decodes as the zero value, and
// EffectiveMemoryModel reads that as discrete.
func TestDecodeIgnoresUnknownFields(t *testing.T) {
	m, err := Decode([]byte(`{
		"v":1,"type":"capacity","mid":"m_1","ts":"2026-12-20T12:00:00Z",
		"state":"active",
		"gpu":{"name":"7900 XTX","backend":"vulkan",
		       "vram_total_mb":24564,"vram_free_mb":4100},
		"bench":{"qwen3-14b-q4_tok_s":31},
		"models":[{"id":"qwen3-14b-q4","digest":"sha256:9f2c","slots_free":2}],
		"queue":{"depth":1},
		"tiers":["open"],
		"spot":{"queue":"discounted"},"preempt":true,"seed":"s1",
		"peer":"guildB","p2p":{"endpoint":"hint"},
		"receipt":{"sig":"rs1"},
		"mystery": 42}`))
	if err != nil {
		t.Fatalf("Decode with unknown fields errored: %v", err)
	}
	c, ok := m.(*Capacity)
	if !ok {
		t.Fatalf("decoded to %T, want *Capacity", m)
	}
	if c.State != NodeStateActive || c.Queue.Depth != 1 || len(c.Models) != 1 ||
		c.Models[0].SlotsFree != 2 || c.GPU.VRAMFreeMB != 4100 ||
		c.GPU.MemoryModel != "" ||
		c.GPU.EffectiveMemoryModel() != MemoryModelDiscrete ||
		c.Bench["qwen3-14b-q4_tok_s"] != 31 {
		t.Fatalf("known fields corrupted by unknown fields: %+v", *c)
	}
}

// TestDecodeBadFrames: malformed JSON, and a known type with a
// wrongly-typed field, are errors — the caller maps those to
// error{code: "bad_message"}.
func TestDecodeBadFrames(t *testing.T) {
	cases := []string{
		`not json at all`,
		`[1,2,3]`,
		`null`,
		`{}`,
		`{"v":1,"mid":"m","ts":"2026-12-20T12:00:00Z"}`,
		`{"v":1,"type":"","mid":"m","ts":"2026-12-20T12:00:00Z"}`,
		`{"v":1,"type":"welcome","mid":"m","ts":"2026-12-20T12:00:00Z",` +
			`"heartbeat_s":"ten"}`,
		`{"v":1,"type":"capacity","mid":"m","ts":"2026-12-20T12:00:00Z",` +
			`"models":[{"slots_free":"two"}]}`,
	}
	for _, wire := range cases {
		if _, err := Decode([]byte(wire)); err == nil {
			t.Fatalf("Decode(%s) succeeded, want an error", wire)
		}
	}
}

// TestAcceptsVersion pins the N−1 rule: a receiver accepts the current
// version and the one before it; version 0 never existed, so while
// Version is 1 only 1 is accepted. The accepts() table covers the
// rule at every cur a future bump passes through.
func TestAcceptsVersion(t *testing.T) {
	if !AcceptsVersion(Version) {
		t.Fatalf("current version %d not accepted", Version)
	}
	if AcceptsVersion(Version + 1) {
		t.Fatalf("newer version %d accepted", Version+1)
	}
	if AcceptsVersion(Version-1) && Version == 1 {
		t.Fatalf("version 0 never existed; it must not be accepted")
	}
	cases := []struct {
		cur, v int
		want   bool
	}{
		{1, 0, false}, {1, 1, true}, {1, 2, false},
		{2, 0, false}, {2, 1, true}, {2, 2, true}, {2, 3, false},
		{3, 1, false}, {3, 2, true}, {3, 3, true}, {3, 4, false},
	}
	for _, tc := range cases {
		if got := accepts(tc.cur, tc.v); got != tc.want {
			t.Fatalf(
				"accepts(cur=%d, v=%d) = %v, want %v",
				tc.cur,
				tc.v,
				got,
				tc.want,
			)
		}
	}
}

// TestMarshalValidatesEnvelope: the fields a receiver relies on are
// checked at the sender — a mislabeled or ill-formed frame is silently
// ignored downstream, so Marshal is where it must fail.
func TestMarshalValidatesEnvelope(t *testing.T) {
	good := env(TypeHello, "m_1")
	hello := &Hello{
		Envelope: good,
		NodeID:   "n_1",
		Token:    "t",
		Daemon:   DaemonReport{Name: "daemon"},
	}
	if _, err := Marshal(hello); err != nil {
		t.Fatalf("well-formed hello rejected: %v", err)
	}

	cases := []struct {
		name string
		msg  Message
	}{
		{
			"missing mid",
			&Hello{
				Envelope: Envelope{V: Version, Type: TypeHello, TS: testTime},
			},
		},
		{
			"zero ts",
			&Hello{Envelope: Envelope{V: Version, Type: TypeHello, MID: "m_1"}},
		},
		{
			"empty type",
			&Hello{Envelope: Envelope{V: Version, MID: "m_1", TS: testTime}},
		},
		{
			"wrong version",
			&Hello{
				Envelope: Envelope{
					V:    Version + 1,
					Type: TypeHello,
					MID:  "m_1",
					TS:   testTime,
				},
			},
		},
		{
			"unregistered type",
			&Hello{Envelope: env("helloo", "m_1"), Token: "t"},
		},
		{"cross-labeled struct", &Welcome{Envelope: env(TypeHello, "m_1")}},
		{
			"Unknown with registered type",
			&Unknown{Envelope: env(TypeHello, "m_1")},
		},
	}
	for _, tc := range cases {
		if _, err := Marshal(tc.msg); err == nil {
			t.Fatalf("%s: Marshal succeeded, want an error", tc.name)
		}
	}

	// A deliberately constructed Unknown is allowed through — a relay
	// may forward frames it does not understand.
	if _, err := Marshal(
		&Unknown{Envelope: env("model.load", "m_2")},
	); err != nil {
		t.Fatalf("Unknown rejected: %v", err)
	}

	// Frame-carrying Unknowns are validated against the frame's own
	// envelope, not the struct's claim about it.
	e := env("model.load", "m_2")
	frameMisuse := []struct {
		name string
		msg  Message
	}{
		{
			"envelope ts disagrees with frame",
			&Unknown{
				Envelope: Envelope{
					V:    2,
					Type: "peer",
					MID:  "m_2",
					TS:   testTime.Add(time.Minute),
				},
				Frame: []byte(
					`{"v":2,"type":"peer","mid":"m_2","ts":"2026-12-20T12:00:00Z"}`,
				),
			},
		},
		{
			"frame of a registered type",
			&Unknown{
				Envelope: e,
				Frame: []byte(
					`{"v":1,"type":"job.start","mid":"m_2","ts":"2026-12-20T12:00:00Z"}`,
				),
			},
		},
		{
			"envelope disagrees with frame",
			&Unknown{
				Envelope: e,
				Frame: []byte(
					`{"v":1,"type":"peer","mid":"m_9","ts":"2026-12-20T12:00:00Z"}`,
				),
			},
		},
		{
			"frame without a type",
			&Unknown{Envelope: e, Frame: []byte(`{"x":1}`)},
		},
	}
	for _, tc := range frameMisuse {
		if _, err := Marshal(tc.msg); err == nil {
			t.Fatalf("%s: Marshal succeeded, want an error", tc.name)
		}
	}

	// The one legitimate Frame-carrying form — envelope matching the
	// frame, type unregistered — forwards verbatim. The frame's ts is
	// the same instant in a +01:00 offset: sameEnvelope compares by
	// instant, so zone-represented envelopes forward too.
	fwdFrame := []byte(
		`{"v":2,"type":"peer","mid":"m_2","ts":"2026-12-20T13:00:00+01:00"}`,
	)
	fwd := &Unknown{
		Envelope: Envelope{V: 2, Type: "peer", MID: "m_2", TS: testTime},
		Frame:    fwdFrame,
	}
	b, err := Marshal(fwd)
	if err != nil {
		t.Fatalf("forwarding Unknown rejected: %v", err)
	}
	if string(b) != string(fwdFrame) {
		t.Fatalf("not verbatim: %s", b)
	}
}

// TestRegistryComplete pins the Type* constants and the Decode
// registry against drift: a new type without a decoder entry would
// silently degrade to *Unknown, and a stale entry would decode types
// nothing constructs. The test parses messages.go's const block, so
// adding a Type* const without wiring it fails here, not in
// production.
func TestRegistryComplete(t *testing.T) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "messages.go", nil, 0)
	if err != nil {
		t.Fatalf("test bug — cannot parse messages.go: %v", err)
	}
	wireNames := map[string]bool{}
	for _, decl := range f.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST {
			continue
		}
		for _, spec := range gd.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			if len(vs.Values) != len(vs.Names) {
				t.Fatalf(
					"test bug — grouped const values in messages.go are not supported",
				)
			}
			for i, name := range vs.Names {
				if !strings.HasPrefix(name.Name, "Type") {
					continue
				}
				lit, ok := vs.Values[i].(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					t.Fatalf(
						"test bug — Type const %s is not a string literal",
						name.Name,
					)
				}
				wireNames[strings.Trim(lit.Value, "\"")] = true
			}
		}
	}
	if len(wireNames) != len(messageTypes) {
		t.Fatalf(
			"%d Type* consts in messages.go, %d messageTypes entries — drift",
			len(wireNames),
			len(messageTypes),
		)
	}
	for name := range wireNames {
		if _, ok := messageTypes[name]; !ok {
			t.Errorf("Type const %q has no messageTypes entry", name)
		}
	}
	for name := range messageTypes {
		if !wireNames[name] {
			t.Errorf("messageTypes entry %q matches no Type const", name)
		}
	}
}

// TestChatRequestPassthrough: request is the client's OpenAI body
// relayed verbatim (§5) — unknown sampling parameters survive decode
// and re-encode, absent known parameters stay absent (no fabricated
// temperature=0 or messages:null), and multimodal content arrays and
// uninterpreted message fields (tool_calls, name) pass through.
func TestChatRequestPassthrough(t *testing.T) {
	in := `{"v":1,"type":"job.start","mid":"m_1","ts":"2026-12-20T12:00:00Z",
		 "job":"j_1","model":"q","tier":"open",
		 "request":{"messages":[{"role":"user",
		  "content":[{"type":"text","text":"hi"}]},
		                          {"role":"assistant","content":"hello",
		                           "tool_calls":[{"id":"c1"}],"name":"alice"}],
		            "max_tokens":100,"top_p":0.9,"seed":7}}`
	m, err := Decode([]byte(in))
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	js, ok := m.(*JobStart)
	if !ok {
		t.Fatalf("decoded to %T, want *JobStart", m)
	}
	if js.Request.Temperature != nil {
		t.Fatalf("temperature fabricated: %v", *js.Request.Temperature)
	}
	if js.Request.MaxTokens == nil || *js.Request.MaxTokens != 100 {
		t.Fatalf("max_tokens: %v", js.Request.MaxTokens)
	}
	if len(js.Request.unknown) != 2 || js.Request.unknown["top_p"] == nil ||
		js.Request.unknown["seed"] == nil {
		t.Fatalf("unknown fields not captured: %v", js.Request.unknown)
	}
	if len(js.Request.Messages) != 2 {
		t.Fatalf("messages: %v", js.Request.Messages)
	}
	msg := js.Request.Messages[1]
	if len(msg.unknown) != 2 || msg.unknown["tool_calls"] == nil ||
		msg.unknown["name"] == nil {
		t.Fatalf("message unknown fields not captured: %v", msg.unknown)
	}

	b, err := Marshal(js)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	var relay map[string]any
	if err := json.Unmarshal(b, &relay); err != nil {
		t.Fatalf("marshaled frame is not JSON: %v", err)
	}
	req := relay["request"].(map[string]any)
	if _, ok := req["temperature"]; ok {
		t.Fatalf("absent temperature fabricated on relay: %s", b)
	}
	if req["top_p"] != 0.9 || req["seed"] != float64(7) {
		t.Fatalf("unknown fields dropped on relay: %s", b)
	}
	msgs := req["messages"].([]any)
	content := msgs[0].(map[string]any)["content"].([]any)
	if content[0].(map[string]any)["text"] != "hi" {
		t.Fatalf("multimodal content mangled: %s", b)
	}
	assistant := msgs[1].(map[string]any)
	if assistant["name"] != "alice" || assistant["tool_calls"] == nil {
		t.Fatalf("message fields dropped on relay: %s", b)
	}

	// And the relayed frame decodes back to the same message.
	got, err := Decode(b)
	if err != nil {
		t.Fatalf("re-Decode: %v", err)
	}
	if !reflect.DeepEqual(js, got) {
		t.Fatalf("round trip mismatch:\n got: %#v\nwant: %#v", got, js)
	}
}

// TestChatRequestCaseVariantKeys: a body with a case-variant known key
// ("Temperature") decodes into the known field — encoding/json's own
// case-insensitive rule — and re-emits as one canonical lowercase key,
// never as a duplicate. An absent messages list stays absent.
func TestChatRequestCaseVariantKeys(t *testing.T) {
	m, err := Decode(
		[]byte(
			`{"v":1,"type":"job.start","mid":"m_1","ts":"2026-12-20T12:00:00Z",
		 "job":"j_1","model":"q","tier":"open",
		 "request":{"Temperature":0.7,"max_tokens":100}}`,
		),
	)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	js, ok := m.(*JobStart)
	if !ok {
		t.Fatalf("decoded to %T, want *JobStart", m)
	}
	if js.Request.Temperature == nil || *js.Request.Temperature != 0.7 {
		t.Fatalf("case-variant key not decoded: %v", js.Request.Temperature)
	}
	if js.Request.unknown != nil {
		t.Fatalf(
			"case-variant key survived into unknown: %v",
			js.Request.unknown,
		)
	}
	b, err := Marshal(js)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	var relay map[string]any
	if err := json.Unmarshal(b, &relay); err != nil {
		t.Fatalf("marshaled frame is not JSON: %v", err)
	}
	req := relay["request"].(map[string]any)
	if req["temperature"] != 0.7 {
		t.Fatalf("canonical key wrong: %s", b)
	}
	if _, ok := req["Temperature"]; ok {
		t.Fatalf("duplicate case-variant key on relay: %s", b)
	}
	if _, ok := req["messages"]; ok {
		t.Fatalf("absent messages fabricated on relay: %s", b)
	}
}

// TestChatRequestFoldVariantKeys: a key that Unicode-folds onto a
// known field (U+017F long s → "stream") belongs to the known side —
// encoding/json folds it into the struct field — and must not survive
// into unknown, or the relay would emit two keys.
func TestChatRequestFoldVariantKeys(t *testing.T) {
	m, err := Decode(
		[]byte(
			`{"v":1,"type":"job.start","mid":"m_1","ts":"2026-12-20T12:00:00Z",
		 "job":"j_1","model":"q","tier":"open",
		 "request":{"\u017ftream":true}}`,
		),
	)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	js, ok := m.(*JobStart)
	if !ok {
		t.Fatalf("decoded to %T, want *JobStart", m)
	}
	if js.Request.Stream == nil || !*js.Request.Stream {
		t.Fatalf(
			"fold-variant key not decoded into the known field: %v",
			js.Request.Stream,
		)
	}
	if js.Request.unknown != nil {
		t.Fatalf(
			"fold-variant key survived into unknown: %v",
			js.Request.unknown,
		)
	}
	b, err := Marshal(js)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	var relay map[string]any
	if err := json.Unmarshal(b, &relay); err != nil {
		t.Fatalf("marshaled frame is not JSON: %v", err)
	}
	req := relay["request"].(map[string]any)
	if req["stream"] != true {
		t.Fatalf("canonical key wrong: %s", b)
	}
	if _, ok := req["\u017ftream"]; ok {
		t.Fatalf("duplicate fold-variant key on relay: %s", b)
	}
}

// TestChatMessageNormalizations pins the documented edge behavior:
// content:null is preserved verbatim (the canonical value on
// assistant tool_calls messages), message-level case-variant keys
// re-emit canonically, and an empty messages list relays as absent.
func TestChatMessageNormalizations(t *testing.T) {
	m, err := Decode(
		[]byte(
			`{"v":1,"type":"job.start","mid":"m_1","ts":"2026-12-20T12:00:00Z",
		 "job":"j_1","model":"q","tier":"open",
		 "request":{"messages":[{"Role":"assistant","content":null}]}}`,
		),
	)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	js, ok := m.(*JobStart)
	if !ok {
		t.Fatalf("decoded to %T, want *JobStart", m)
	}
	if len(js.Request.Messages) != 1 ||
		js.Request.Messages[0].Role != "assistant" {
		t.Fatalf("messages: %+v", js.Request.Messages)
	}
	if js.Request.Messages[0].Content == nil ||
		string(js.Request.Messages[0].Content) != "null" {
		t.Fatalf(
			"content:null not preserved: %q",
			js.Request.Messages[0].Content,
		)
	}
	b, err := Marshal(js)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	var relay map[string]any
	if err := json.Unmarshal(b, &relay); err != nil {
		t.Fatalf("marshaled frame is not JSON: %v", err)
	}
	msgs := relay["request"].(map[string]any)["messages"].([]any)
	msg := msgs[0].(map[string]any)
	if _, ok := msg["Role"]; ok {
		t.Fatalf("case-variant message key duplicated: %s", b)
	}
	if msg["role"] != "assistant" || msg["content"] != nil {
		t.Fatalf("message mangled on relay: %s", b)
	}

	// An empty messages list relays as absent (documented in
	// ChatRequest): not a valid request, not fabricated either.
	m, err = Decode(
		[]byte(
			`{"v":1,"type":"job.start","mid":"m_1","ts":"2026-12-20T12:00:00Z",
		 "job":"j_1","model":"q","tier":"open",
		 "request":{"messages":[]}}`,
		),
	)
	if err != nil {
		t.Fatalf("Decode empty messages: %v", err)
	}
	js = m.(*JobStart)
	b, err = Marshal(js)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if err := json.Unmarshal(b, &relay); err != nil {
		t.Fatalf("marshaled frame is not JSON: %v", err)
	}
	if _, ok := relay["request"].(map[string]any)["messages"]; ok {
		t.Fatalf("empty messages fabricated on relay: %s", b)
	}

	// The remaining documented normalizations: messages:[null] relays
	// as [{}], a message with role:"" relays without the key, and
	// request:null relays as {}.
	m, err = Decode(
		[]byte(
			`{"v":1,"type":"job.start","mid":"m_1","ts":"2026-12-20T12:00:00Z",
		 "job":"j_1","model":"q","tier":"open",
		 "request":{"messages":[null,{"role":"","content":"hi"}]}}`,
		),
	)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	js = m.(*JobStart)
	b, err = Marshal(js)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if err := json.Unmarshal(b, &relay); err != nil {
		t.Fatalf("marshaled frame is not JSON: %v", err)
	}
	msgs = relay["request"].(map[string]any)["messages"].([]any)
	if len(msgs) != 2 || len(msgs[0].(map[string]any)) != 0 {
		t.Fatalf("messages:[null] not relayed as [{}]: %s", b)
	}
	if _, ok := msgs[1].(map[string]any)["role"]; ok {
		t.Fatalf("role:\"\" fabricated on relay: %s", b)
	}
	if msgs[1].(map[string]any)["content"] != "hi" {
		t.Fatalf("content lost on relay: %s", b)
	}

	m, err = Decode(
		[]byte(
			`{"v":1,"type":"job.start","mid":"m_1","ts":"2026-12-20T12:00:00Z",
		 "job":"j_1","model":"q","tier":"open",
		 "request":null}`,
		),
	)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	js = m.(*JobStart)
	b, err = Marshal(js)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if err := json.Unmarshal(b, &relay); err != nil {
		t.Fatalf("marshaled frame is not JSON: %v", err)
	}
	if req := relay["request"].(map[string]any); len(req) != 0 {
		t.Fatalf("request:null not relayed as {}: %s", b)
	}
}

// TestChatRequestMaxCompletionTokensAlias pins the alias rule (#212):
// max_completion_tokens is OpenAI's current name for max_tokens, and
// the engine answers a body carrying both words for the one field
// with a 400. The alias decodes into MaxTokens and is never
// re-emitted; with both words present the declared max_tokens stands;
// a value that is not a number relays verbatim, fabricating nothing.
func TestChatRequestMaxCompletionTokensAlias(t *testing.T) {
	// The alias alone: it becomes the ceiling, one canonical word on
	// the wire, and re-decodes to the same message.
	m, err := Decode(
		[]byte(
			`{"v":1,"type":"job.start","mid":"m_1","ts":"2026-12-20T12:00:00Z",
		 "job":"j_1","model":"q","tier":"open",
		 "request":{"messages":[{"role":"user","content":"hi"}],
		  "max_completion_tokens":3000}}`,
		),
	)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	js, ok := m.(*JobStart)
	if !ok {
		t.Fatalf("decoded to %T, want *JobStart", m)
	}
	if js.Request.MaxTokens == nil || *js.Request.MaxTokens != 3000 {
		t.Fatalf("alias not decoded: %v", js.Request.MaxTokens)
	}
	if js.Request.unknown != nil {
		t.Fatalf("alias survived into unknown: %v", js.Request.unknown)
	}
	b, err := Marshal(js)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	var relay map[string]any
	if err := json.Unmarshal(b, &relay); err != nil {
		t.Fatalf("marshaled frame is not JSON: %v", err)
	}
	req := relay["request"].(map[string]any)
	if req["max_tokens"] != float64(3000) {
		t.Fatalf("canonical word wrong: %s", b)
	}
	if _, ok := req["max_completion_tokens"]; ok {
		t.Fatalf("alias re-emitted beside the declared word: %s", b)
	}
	got, err := Decode(b)
	if err != nil {
		t.Fatalf("re-Decode: %v", err)
	}
	if !reflect.DeepEqual(js, got) {
		t.Fatalf("round trip mismatch:\n got: %#v\nwant: %#v", got, js)
	}

	// Both words present: the declared max_tokens stands, and the
	// alias is dropped — never two words for one field on the wire.
	m, err = Decode(
		[]byte(
			`{"v":1,"type":"job.start","mid":"m_1","ts":"2026-12-20T12:00:00Z",
		 "job":"j_1","model":"q","tier":"open",
		 "request":{"max_tokens":100,"max_completion_tokens":8192}}`,
		),
	)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	js = m.(*JobStart)
	if js.Request.MaxTokens == nil || *js.Request.MaxTokens != 100 {
		t.Fatalf("declared word displaced: %v", js.Request.MaxTokens)
	}
	b, err = Marshal(js)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	relay = nil
	if err := json.Unmarshal(b, &relay); err != nil {
		t.Fatalf("marshaled frame is not JSON: %v", err)
	}
	req = relay["request"].(map[string]any)
	if req["max_tokens"] != float64(100) {
		t.Fatalf("declared word wrong: %s", b)
	}
	if _, ok := req["max_completion_tokens"]; ok {
		t.Fatalf("alias re-emitted beside the declared word: %s", b)
	}

	// A case-variant alias folds the same way, and the fold is
	// deterministic across map iteration orders.
	m, err = Decode(
		[]byte(
			`{"v":1,"type":"job.start","mid":"m_1","ts":"2026-12-20T12:00:00Z",
		 "job":"j_1","model":"q","tier":"open",
		 "request":{"Max_Completion_Tokens":200}}`,
		),
	)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	js = m.(*JobStart)
	if js.Request.MaxTokens == nil || *js.Request.MaxTokens != 200 {
		t.Fatalf("case-variant alias not decoded: %v", js.Request.MaxTokens)
	}

	// Malformed aliases are dropped and fabricate no ceiling: a
	// string, a null, and a fractional float each vanish, and
	// MaxTokens stays absent — the file's own rule for invalid
	// shapes of known fields.
	for name, val := range map[string]string{
		"string": `"8192"`,
		"null":   `null`,
		"float":  `81.92`,
	} {
		m, err := Decode(
			[]byte(
				`{"v":1,"type":"job.start","mid":"m_1","ts":"2026-12-20T12:00:00Z",` +
					`"job":"j_1","model":"q","tier":"open",` +
					`"request":{"max_completion_tokens":` + val + `}}`,
			),
		)
		if err != nil {
			t.Fatalf("Decode %s: %v", name, err)
		}
		js := m.(*JobStart)
		if js.Request.MaxTokens != nil {
			t.Fatalf("%s: ceiling fabricated: %v", name, *js.Request.MaxTokens)
		}
		if js.Request.unknown != nil {
			t.Fatalf("%s: malformed alias not dropped: %v",
				name, js.Request.unknown)
		}
		b, err := Marshal(js)
		if err != nil {
			t.Fatalf("Marshal %s: %v", name, err)
		}
		if strings.Contains(string(b), "max_completion_tokens") {
			t.Fatalf("%s: malformed alias re-emitted: %s", name, b)
		}
		if strings.Contains(string(b), "max_tokens") {
			t.Fatalf("%s: ceiling fabricated on relay: %s", name, b)
		}
	}

	// Two case-variant aliases in one body: both keys are dropped,
	// and the lowest key (Max_Completion_Tokens, the capital M) wins
	// the fold — the decode is deterministic
	// whatever the map's iteration order.
	m, err = Decode(
		[]byte(
			`{"v":1,"type":"job.start","mid":"m_1","ts":"2026-12-20T12:00:00Z",` +
				`"job":"j_1","model":"q","tier":"open",` +
				`"request":{"max_completion_tokens":200,` +
				`"Max_Completion_Tokens":300}}`,
		),
	)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	js = m.(*JobStart)
	if js.Request.MaxTokens == nil || *js.Request.MaxTokens != 300 {
		t.Fatalf("lowest-key value not taken: %v", js.Request.MaxTokens)
	}
	if js.Request.unknown != nil {
		t.Fatalf("variant aliases survived into unknown: %v", js.Request.unknown)
	}
}
