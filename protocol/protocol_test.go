package protocol

import (
	"reflect"
	"testing"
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
	m, err := Decode([]byte(`{"type": "link.granted", "node_id": "n_7f3a", "token": "ntok_x"}`))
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

	m, err = Decode([]byte(`{"type": "stream.delta", "job": "j_01H", "text": "Hello"}`))
	if err != nil {
		t.Fatalf("stream.delta: %v", err)
	}
	d, ok := m.(*StreamDelta)
	if !ok {
		t.Fatalf("stream.delta: decoded to %T, want *StreamDelta", m)
	}
	if d.Job != "j_01H" || d.Text != "Hello" || d.Reasoning != "" || d.ToolCall != nil {
		t.Fatalf("stream.delta: got %+v", *d)
	}
}

// TestDecodeUnknownMessageType: an unregistered message type — §8's
// reserved model.load — decodes without error to *Unknown carrying the
// envelope. Receivers MUST ignore unknown message types; this pins
// that "ignore" is the default outcome, not an error path.
func TestDecodeUnknownMessageType(t *testing.T) {
	m, err := Decode([]byte(`{"v":1,"type":"model.load","mid":"m_1",
	                          "ts":"2026-12-20T12:00:00Z","model":"qwen3-14b-q4"}`))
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
// pinned here, not assumed from encoding/json.
func TestDecodeIgnoresUnknownFields(t *testing.T) {
	m, err := Decode([]byte(`{
		"v":1,"type":"capacity","mid":"m_1","ts":"2026-12-20T12:00:00Z",
		"state":"active",
		"gpu":{"name":"7900 XTX","backend":"vulkan","vram_total_mb":24564,"vram_free_mb":4100},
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
		`{"v":1,"type":"welcome","mid":"m","ts":"2026-12-20T12:00:00Z","heartbeat_s":"ten"}`,
		`{"v":1,"type":"capacity","mid":"m","ts":"2026-12-20T12:00:00Z","models":[{"slots_free":"two"}]}`,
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
			t.Fatalf("accepts(cur=%d, v=%d) = %v, want %v", tc.cur, tc.v, got, tc.want)
		}
	}
}

// TestMarshalValidatesEnvelope: the fields a receiver relies on are
// checked at the sender — a mislabeled or ill-formed frame is silently
// ignored downstream, so Marshal is where it must fail.
func TestMarshalValidatesEnvelope(t *testing.T) {
	good := env(TypeHello, "m_1")
	hello := &Hello{Envelope: good, NodeID: "n_1", Token: "t", Daemon: DaemonReport{Name: "beadle"}}
	if _, err := Marshal(hello); err != nil {
		t.Fatalf("well-formed hello rejected: %v", err)
	}

	cases := []struct {
		name string
		msg  Message
	}{
		{"missing mid", &Hello{Envelope: Envelope{V: Version, Type: TypeHello, TS: testTime}}},
		{"zero ts", &Hello{Envelope: Envelope{V: Version, Type: TypeHello, MID: "m_1"}}},
		{"empty type", &Hello{Envelope: Envelope{V: Version, MID: "m_1", TS: testTime}}},
		{"wrong version", &Hello{Envelope: Envelope{V: Version + 1, Type: TypeHello, MID: "m_1", TS: testTime}}},
		{"unregistered type", &Hello{Envelope: env("helloo", "m_1"), Token: "t"}},
	}
	for _, tc := range cases {
		if _, err := Marshal(tc.msg); err == nil {
			t.Fatalf("%s: Marshal succeeded, want an error", tc.name)
		}
	}

	// A deliberately constructed Unknown is allowed through — a relay
	// may forward frames it does not understand.
	if _, err := Marshal(&Unknown{Envelope: env("model.load", "m_2")}); err != nil {
		t.Fatalf("Unknown rejected: %v", err)
	}
}
