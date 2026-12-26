package protocol

// Deterministic sweeps of the hostile-input shapes the fuzz corpus
// seeds (issue #364): truncation of every valid frame at every byte
// offset (a connection that dies mid-frame), huge lengths, and the
// version-skew contract — an old client's frames against the
// current decoder. The fuzz targets hold the same invariants under
// mutation; these pin them in one suite run, every run.

import (
	"encoding/json"
	"math"
	"strconv"
	"strings"
	"testing"
	"time"
)

// truncationFrames is every well-formed frame the sweep cuts up:
// the fuzz seeds, plus one valid frame per registered type from the
// wire cases, plus a proposal (the one wire type the golden cases
// predate).
func truncationFrames(t *testing.T) []string {
	t.Helper()
	frames := append([]string{}, wireSeedFrames...)
	for _, tc := range wireCases {
		b, err := Marshal(tc.msg)
		if err != nil {
			t.Fatalf("%s: Marshal: %v", tc.name, err)
		}
		frames = append(frames, string(b))
	}
	frames = append(frames, fuzzProposalFrame(t))
	return frames
}

func fuzzProposalFrame(t *testing.T) string {
	t.Helper()
	b, err := Marshal(&ModelPropose{
		Envelope:  env(TypeModelPropose, "m_prop"),
		Model:     "mock-8b-q4",
		Container: ContainerGGUF,
		Quant:     "q4_0",
		Context:   8192,
		Engine:    "llama.cpp",
		Files: []ModelFile{{
			Name: "mock-8b-q4.gguf", SHA256: fuzzDigest, Bytes: 12345,
		}},
	})
	if err != nil {
		t.Fatalf("proposal: Marshal: %v", err)
	}
	return string(b)
}

// TestDecodeEveryTruncation walks every byte prefix of every valid
// frame — a mid-stream disconnect hands the decoder a cut frame —
// and every prefix closed early with a `}` (a sender that emitted a
// structurally partial object, its trailing fields dropped). The
// bare prefixes are never valid JSON — a single JSON object's outer
// brace does not close until the last byte — so they pin the
// invalid-frame refusal path. The closed-early forms do reach the
// typed decode path with partial data: a job.start carrying an
// envelope and nothing else decodes, and the receiver's contract is
// the fuzz target's own — exactly one of message and error, never a
// panic, and a decoded *Unknown re-emits verbatim or Marshal
// refuses it by name. Mutation fuzzing reaches these neighborhoods
// eventually; the sweep holds them on every run.
func TestDecodeEveryTruncation(t *testing.T) {
	for _, frame := range truncationFrames(t) {
		forms := make([]string, 0, 2*len(frame)+2)
		for i := 0; i <= len(frame); i++ {
			forms = append(forms, frame[:i], frame[:i]+"}")
		}
		for _, form := range forms {
			b := []byte(form)
			msg, err := Decode(b)
			if (err != nil) != (msg == nil) {
				t.Fatalf("Decode(%q) = (%v, %v): exactly one of message "+
					"and error must be nil", b, msg, err)
			}
			if err != nil {
				continue
			}
			out, err := Marshal(msg)
			if err != nil {
				continue
			}
			if u, ok := msg.(*Unknown); ok {
				if string(out) != string(u.Frame) {
					t.Fatalf(
						"Marshal of decoded Unknown gave %q, frame was %q",
						out, u.Frame,
					)
				}
			}
		}
	}
}

// TestDecodeHugeValues pins each hostile-size refusal by name: a
// number past the field's integer range is a bad frame, a float past
// float64 is a bad frame, a year outside RFC3339's four digits is a
// bad frame, and nesting past encoding/json's depth limit is a bad
// frame. In-range extremes decode. The hub's ReadLimit bounds the
// frame before it arrives; nothing here relies on that.
func TestDecodeHugeValues(t *testing.T) {
	overflow := []string{
		`{"v":1,"type":"welcome","mid":"m","ts":"2025-01-01T00:00:00Z",` +
			`"heartbeat_s":9223372036854775808}`,
		`{"v":99999999999999999999,"type":"error","mid":"m",` +
			`"ts":"2025-01-01T00:00:00Z"}`,
		`{"v":1,"type":"capacity","mid":"m","ts":"2025-01-01T00:00:00Z",` +
			`"gpu":{"vram_total_mb":9223372036854775808}}`,
		`{"v":1,"type":"stream.done","mid":"m","ts":"2025-01-01T00:00:00Z",` +
			`"job":"j","usage_report":{"prompt_tokens":9223372036854775808}}`,
		`{"v":1,"type":"job.start","mid":"m","ts":"2025-01-01T00:00:00Z",` +
			`"job":"j","model":"m",` +
			`"request":{"max_tokens":9223372036854775808}}`,
		`{"v":1,"type":"challenge.result","mid":"m",` +
			`"ts":"2025-01-01T00:00:00Z","probes":[{"probe":"p",` +
			`"logprobs":[{"token":"t","logprob":1e999}]}]}`,
		`{"v":1,"type":"job.start","mid":"m","ts":"2025-01-01T00:00:00Z",` +
			`"job":"j","model":"m","request":{"temperature":1e999}}`,
		`{"v":1,"type":"error","mid":"m","ts":"10000-01-01T00:00:00Z",` +
			`"code":"x"}`,
	}
	for _, wire := range overflow {
		if _, err := Decode([]byte(wire)); err == nil {
			t.Errorf("Decode(%q) succeeded, want a refusal",
				wire[:min(len(wire), 64)])
		}
	}

	deep := `{"v":1,"type":"hello","mid":"m","ts":"2025-01-01T00:00:00Z",` +
		`"x":` + strings.Repeat("[", 10001) + strings.Repeat("]", 10001) + `}`
	if _, err := Decode([]byte(deep)); err == nil {
		t.Error("Decode of 10001-deep nesting succeeded, want a refusal")
	}

	// In-range extremes are values, not refusals: MaxInt64 in the
	// wire's 64-bit integer fields, MaxInt32 in an int field (the
	// largest value in-range on every platform Go defines an int),
	// and a string a full frame wide.
	m, err := Decode([]byte(
		`{"v":1,"type":"welcome","mid":"m","ts":"2025-01-01T00:00:00Z",` +
			`"heartbeat_s":9223372036854775807,"catalog_version":2147483647,` +
			`"server_time":"2025-01-01T00:00:00Z"}`,
	))
	if err != nil {
		t.Fatalf("welcome at the int extremes: %v", err)
	}
	w, ok := m.(*Welcome)
	if !ok {
		t.Fatalf("welcome at the int extremes decoded to %T", m)
	}
	if w.HeartbeatS != math.MaxInt64 || w.CatalogVersion != math.MaxInt32 {
		t.Fatalf("welcome extremes decoded as %+v", *w)
	}

	big := strings.Repeat("n", MaxFrameBytes-512)
	m, err = Decode([]byte(
		`{"v":1,"type":"hello","mid":"m","ts":"2025-01-01T00:00:00Z",` +
			`"node_id":"` + big + `","token":"t"}`,
	))
	if err != nil {
		t.Fatalf("hello with a MaxFrameBytes-scale node_id: %v", err)
	}
	h, ok := m.(*Hello)
	if !ok {
		t.Fatalf("hello with a huge node_id decoded to %T", m)
	}
	if len(h.NodeID) != len(big) {
		t.Fatalf("huge node_id decoded as %d bytes, want %d",
			len(h.NodeID), len(big))
	}
	roundTrip(t, "hello with a frame-scale node_id", h)
}

// parseTS builds a time from an RFC3339 string the way Decode does,
// so a round-tripped ts compares equal to its source (two fixed
// zones of equal offset parse to equal Locations; a hand-named one
// would not).
func parseTS(t *testing.T, s string) time.Time {
	t.Helper()
	ts, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatalf("test bug — %q is not RFC3339: %v", s, err)
	}
	return ts
}

// edgeEnv is env() with a controllable ts.
func edgeEnv(typ, mid string, ts time.Time) Envelope {
	return Envelope{V: Version, Type: typ, MID: mid, TS: ts}
}

// TestRoundTripEdgeValues walks every message type through
// Marshal→Decode→DeepEqual at the edges (issue #364): empty and nil
// lists, unicode identities, in-range extreme numbers, sub-second
// and offset timestamps, and the catalog fields the golden wire
// cases predate (artifacts, rates, challenge, assurance_min,
// max_output_tokens, reasoning). The wire cases pin each type's
// documented shape; these pin that the shape holds at the edges.
func TestRoundTripEdgeValues(t *testing.T) {
	offsetTS := parseTS(t, "2025-06-01T12:00:00+05:45")
	nanoTS := parseTS(t, "2025-06-01T12:00:00.123456789Z")

	capsDispatch := &ChallengeDispatch{
		Envelope:  env(TypeChallengeDispatch, "m"),
		Challenge: strings.Repeat("c", MaxChallengeIDLen),
		Model:     strings.Repeat("m", MaxChallengeIDLen),
		Signature: "ed25519:x",
		Probes:    probesAtTheCaps(),
	}

	msgs := []struct {
		name string
		msg  Message
	}{
		{
			"hello unicode and offsets",
			&Hello{
				Envelope: edgeEnv(TypeHello, "m_雪", offsetTS),
				NodeID:   "nőde-雪花-🛡",
				Token:    strings.Repeat("t", 1024),
				Daemon:   DaemonReport{Name: "guild", Engine: "llama.cpp b9999"},
			},
		},
		{
			"welcome int extremes",
			&Welcome{
				Envelope:       edgeEnv(TypeWelcome, "m", nanoTS),
				HeartbeatS:     math.MaxInt64,
				CatalogVersion: math.MaxInt32,
				ServerTime:     nanoTS,
			},
		},
		{
			"capacity nil lists",
			&Capacity{Envelope: env(TypeCapacity, "m")},
		},
		{
			"capacity empty lists",
			&Capacity{
				Envelope: edgeEnv(TypeCapacity, "m", testTime),
				Bench:    map[string]float64{},
				Models:   []ModelSlot{},
			},
		},
		{
			"capacity extreme values",
			&Capacity{
				Envelope: env(TypeCapacity, "m"),
				State:    NodeStateUnhealthy,
				GPU: GPUReport{
					Name:        "雪花卡",
					Backend:     "metal",
					MemoryModel: MemoryModelUnified,
					VRAMTotalMB: math.MaxInt32,
					VRAMFreeMB:  0,
				},
				Engine: EngineReport{
					Family:  "llama.cpp",
					Version: strings.Repeat("b", 64),
					Mode:    EngineModeAttached,
				},
				Bench: map[string]float64{
					"m_tok_s": math.MaxFloat64, "neg": -math.MaxFloat64,
					"tiny": 5e-324, "zero": 0,
				},
				Models: []ModelSlot{{
					ID: "雪花-8b", Digest: strings.Repeat("a", 64),
					Assurance: AssuranceDeclared, SlotsFree: math.MaxInt32,
				}},
				Queue: QueueReport{Depth: math.MinInt32},
			},
		},
		{
			"catalog.update every newer field",
			&CatalogUpdate{
				Envelope:       env(TypeCatalogUpdate, "m"),
				CatalogVersion: math.MaxInt32,
				Signature:      "ed25519:" + strings.Repeat("s", 128),
				Catalog: Catalog{Models: []ModelEntry{{
					ID: "雪花-14b", Quant: "q4_k_m", Context: math.MaxInt32,
					Price:     Price{InPer1k: math.MaxInt64, OutPer1k: math.MinInt64},
					TierMin:   "t3",
					Files:     []ModelFile{},
					Artifacts: []ArtifactSet{{Format: ContainerSafetensors, Files: nil}},
					Rates:     &EntryRates{Hash: &Price{InPer1k: 1, OutPer1k: 2}},
					Challenge: &ChallengeSpec{References: []ChallengeReference{{
						Probe:    "p",
						Logprobs: []float64{-math.MaxFloat64, 0, math.MaxFloat64},
					}}},
					AssuranceMin:    AssuranceHashVerified,
					MaxOutputTokens: math.MaxInt32,
					Reasoning:       true,
				}}},
			},
		},
		{
			"catalog.update empty models",
			&CatalogUpdate{
				Envelope: env(TypeCatalogUpdate, "m"),
				Catalog:  Catalog{Models: []ModelEntry{}},
			},
		},
		{
			"job.start empty request",
			&JobStart{Envelope: env(TypeJobStart, "m"), Job: "j_雪", Model: "m"},
		},
		{
			"job.start edge request",
			&JobStart{
				Envelope: env(TypeJobStart, "m"),
				Job:      "j",
				Model:    "m",
				Request: ChatRequest{
					Messages: []ChatMessage{{
						Role: "user",
						Content: json.RawMessage(
							`"雪花🛡` + strings.Repeat("雪", 64) + `"`,
						),
					}},
					Temperature: ptr(math.MaxFloat64),
					MaxTokens:   ptr(math.MaxInt64),
					Stream:      ptr(false),
				},
			},
		},
		{
			"job.reject unicode",
			&JobReject{
				Envelope: env(TypeJobReject, "m"),
				Job:      "j_🛡",
				Reason:   "overloaded",
			},
		},
		{
			"job.cancel",
			&JobCancel{Envelope: env(TypeJobCancel, "m"), Job: "j"},
		},
		{
			"challenge.dispatch at the caps",
			capsDispatch,
		},
		{
			"challenge.result empty everything",
			&ChallengeResult{
				Envelope:  env(TypeChallengeResult, "m"),
				Challenge: "c",
				Model:     "m",
				Probes:    []ProbeResult{},
			},
		},
		{
			"challenge.result edge captures",
			&ChallengeResult{
				Envelope:  env(TypeChallengeResult, "m"),
				Challenge: "c",
				Model:     "m",
				Probes: []ProbeResult{{
					Probe:        "p",
					FinishReason: "雪花",
					Text:         "",
					Logprobs: []TokenLogprob{{
						Token:   " 雪花",
						Logprob: -math.MaxFloat64,
						// Top is omitempty: an empty list is the wire's
						// absent and decodes to nil, so nil is the edge that
						// round-trips.
					}},
					UsageReport: UsageReport{
						PromptTokens: math.MaxInt, OutputTokens: 0,
						CachedPromptTokens: math.MaxInt,
					},
				}},
			},
		},
		{
			"model.propose edge files",
			&ModelPropose{
				Envelope:  env(TypeModelPropose, "m"),
				Model:     "雪花-8b",
				Container: ContainerSafetensors,
				Quant:     "q4_0",
				Context:   math.MaxInt64,
				Engine:    "llama.cpp",
				Files: []ModelFile{{
					Name:   "m.safetensors",
					SHA256: strings.Repeat("F", 64),
					Bytes:  math.MaxInt64,
				}},
			},
		},
		{
			"stream.delta all fields",
			&StreamDelta{
				Envelope:  env(TypeStreamDelta, "m"),
				Job:       "j",
				Text:      "雪花",
				Reasoning: "thinking\n\t\"\\",
				ToolCall:  json.RawMessage(`{"id":"call_1"}`),
			},
		},
		{
			"stream.delta null tool_call",
			&StreamDelta{
				Envelope: env(TypeStreamDelta, "m"),
				Job:      "j",
				ToolCall: json.RawMessage(`null`),
			},
		},
		{
			"stream.done zero usage",
			&StreamDone{
				Envelope:     env(TypeStreamDone, "m"),
				Job:          "j",
				FinishReason: "stop",
			},
		},
		{
			"stream.error unicode",
			&StreamError{
				Envelope: env(TypeStreamError, "m"),
				Job:      "j",
				Code:     CodeEngineError,
				Message:  "引擎死了",
			},
		},
		{
			"error without a message",
			&Error{Envelope: env(TypeError, "m"), Code: CodeInternal},
		},
	}
	for _, tc := range msgs {
		roundTrip(t, tc.name, tc.msg)
	}

	// The at-the-caps fixture is also a set the validator accepts:
	// the wire's round-trip edge and the validator's acceptance edge
	// are the same shape, pinned by one fixture.
	if err := ValidateChallenge(capsDispatch); err != nil {
		t.Fatalf("at-the-caps dispatch refused by ValidateChallenge: %v", err)
	}
}

// probesAtTheCaps builds a probe set with every count and bound at
// its cap: MaxChallengeProbes probes, MaxChallengeTokens tokens,
// MaxChallengeTopLogprobs alternatives, and distinct ids — the set
// both round-trips and passes ValidateChallenge (TestRoundTripEdge
// Values asserts both), so the wire edges and the validator's
// acceptance edge stay the same fixture.
func probesAtTheCaps() []ChallengeProbe {
	probes := make([]ChallengeProbe, MaxChallengeProbes)
	for i := range probes {
		probes[i] = ChallengeProbe{
			ID:   "p_" + strconv.Itoa(i),
			Kind: ChallengeLogprob,
			Messages: []ChatMessage{
				{Role: "user", Content: json.RawMessage(`"x"`)},
			},
			MaxTokens:   MaxChallengeTokens,
			Temperature: ptr(2.0),
			TopLogprobs: MaxChallengeTopLogprobs,
		}
	}
	return probes
}

// TestVersionSkewOldClientFrames pins the field-level skew contract
// (issue #364): a daemon one field-generation old sends frames
// without the newer optional objects, and the current decoder must
// read them as zero values — with the Effective* lenses supplying
// the documented defaults (N−1's field-level half). The handshake's
// version gate itself is pinned where it lives: internal/hub's
// TestVersionMatrix and the dialer's TestRejectedHelloRetries.
func TestVersionSkewOldClientFrames(t *testing.T) {
	// A capacity advertisement from before engine, assurance, and
	// memory_model existed: no engine object, no models[].assurance,
	// no gpu.memory_model.
	m, err := Decode([]byte(
		`{"v":1,"type":"capacity","mid":"m_1","ts":"2025-01-01T00:00:00Z",` +
			`"state":"active",` +
			`"gpu":{"name":"7900 XTX","backend":"vulkan",` +
			`"vram_total_mb":24564,"vram_free_mb":4100},` +
			`"bench":{"m-q4_tok_s":31},` +
			`"models":[{"id":"m-q4","digest":"sha256:9f2c","slots_free":2}],` +
			`"queue":{"depth":1}}`,
	))
	if err != nil {
		t.Fatalf("old-client capacity: %v", err)
	}
	c, ok := m.(*Capacity)
	if !ok {
		t.Fatalf("old-client capacity decoded to %T", m)
	}
	if c.Engine != (EngineReport{}) ||
		c.Engine.EffectiveMode() != EngineModeAttached {
		t.Fatalf("absent engine report is not attached: %+v", c.Engine)
	}
	if c.GPU.MemoryModel != "" ||
		c.GPU.EffectiveMemoryModel() != MemoryModelDiscrete {
		t.Fatalf("absent memory model is not discrete: %+v", c.GPU)
	}
	if c.Models[0].Assurance != "" ||
		c.Models[0].EffectiveAssurance() != AssuranceHashVerified {
		t.Fatalf("absent assurance is not hash-verified: %+v", c.Models[0])
	}

	// A stream.done from before cached_prompt_tokens: the billed
	// field reads zero, never a fabricated count.
	m, err = Decode([]byte(
		`{"v":1,"type":"stream.done","mid":"m_2","ts":"2025-01-01T00:00:00Z",` +
			`"job":"j_1","finish_reason":"stop",` +
			`"usage_report":{"prompt_tokens":91,"output_tokens":40}}`,
	))
	if err != nil {
		t.Fatalf("old-client stream.done: %v", err)
	}
	sd, ok := m.(*StreamDone)
	if !ok {
		t.Fatalf("old-client stream.done decoded to %T", m)
	}
	if sd.UsageReport.CachedPromptTokens != 0 {
		t.Fatalf("absent cached count fabricated: %+v", sd.UsageReport)
	}

	// A hello from before the engine identity: the build number
	// floors out at zero — fail-closed, the documented reading.
	m, err = Decode([]byte(
		`{"v":1,"type":"hello","mid":"m_3","ts":"2025-01-01T00:00:00Z",` +
			`"node_id":"n_1","token":"t",` +
			`"daemon":{"name":"daemon","version":"0.1.0","os":"linux"}}`,
	))
	if err != nil {
		t.Fatalf("old-client hello: %v", err)
	}
	h, ok := m.(*Hello)
	if !ok {
		t.Fatalf("old-client hello decoded to %T", m)
	}
	if family, version := ParseEngineIdentity(h.Daemon.Engine); family != "" ||
		version != "" {
		t.Fatalf("blank engine identity split to %q, %q", family, version)
	}
	if ParseEngineBuild(h.Daemon.Engine) != 0 {
		t.Fatalf("blank engine identity has a build number")
	}

	// A catalog entry from before the newer signed fields: every
	// optional half reads zero, and a slot's rung still floors at
	// hash-verified through EffectiveAssurance.
	m, err = Decode([]byte(
		`{"v":1,"type":"catalog.update","mid":"m_4",` +
			`"ts":"2025-01-01T00:00:00Z","catalog_version":1,` +
			`"signature":"ed25519:s",` +
			`"catalog":{"models":[{"id":"m-q4","quant":"q4","context":8192,` +
			`"price":{"in_per_1k":6,"out_per_1k":60},"tier_min":"t3",` +
			`"files":[{"name":"m.gguf","sha256":"` + fuzzDigest + `",` +
			`"bytes":1,"url":"https://hall.example/w"}]}]}}`,
	))
	if err != nil {
		t.Fatalf("old catalog: %v", err)
	}
	cu, ok := m.(*CatalogUpdate)
	if !ok {
		t.Fatalf("old catalog decoded to %T", m)
	}
	e := cu.Catalog.Models[0]
	if len(e.Artifacts) != 0 || e.Rates != nil || e.Challenge != nil ||
		e.AssuranceMin != "" || e.MaxOutputTokens != 0 || e.Reasoning {
		t.Fatalf("newer catalog fields fabricated from an old entry: %+v", e)
	}

	// A frame from a newer peer: v the handshake would refuse still
	// decodes here (version policy is the session's call), and the
	// newer fields it carries are ignored, not fatal.
	m, err = Decode([]byte(
		`{"v":2,"type":"capacity","mid":"m_5","ts":"2025-01-01T00:00:00Z",` +
			`"state":"active","future_field":{"deep":[1,2]},` +
			`"gpu":{"name":"g","backend":"cuda12","vram_total_mb":1,` +
			`"vram_free_mb":1,"future":"x"},` +
			`"queue":{"depth":0}}`,
	))
	if err != nil {
		t.Fatalf("future-client capacity: %v", err)
	}
	if _, ok := m.(*Capacity); !ok {
		t.Fatalf("future-client capacity decoded to %T", m)
	}
}
