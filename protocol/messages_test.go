package protocol

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
)

var testTime = time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

func ptr[T any](v T) *T { return &v }

func env(typ, mid string) Envelope {
	return Envelope{V: Version, Type: typ, MID: mid, TS: testTime}
}

var wireCases = []struct {
	name string
	msg  Message
	want string
}{
	{
		"hello §1",
		&Hello{
			Envelope: env(TypeHello, "m_01H"),
			NodeID:   "n_7f3a",
			Token:    "ntok_x",
			Daemon: DaemonReport{
				Name:    "daemon",
				Version: "0.1.0",
				Engine:  "llama.cpp b1234",
				OS:      "linux",
			},
		},
		`{"v":1,"type":"hello","mid":"m_01H","ts":"2026-12-20T12:00:00Z",
		  "node_id":"n_7f3a","token":"ntok_x",
		  "daemon":{"name":"daemon","version":"0.1.0",
		            "engine":"llama.cpp b1234","os":"linux"}}`,
	},
	{
		"welcome §1",
		&Welcome{
			Envelope:       env(TypeWelcome, "m_02H"),
			HeartbeatS:     10,
			CatalogVersion: 14,
			ServerTime:     testTime,
		},
		`{"v":1,"type":"welcome","mid":"m_02H","ts":"2026-12-20T12:00:00Z",
		  "heartbeat_s":10,"catalog_version":14,
		  "server_time":"2026-12-20T12:00:00Z"}`,
	},
	{
		"capacity §3",
		&Capacity{
			Envelope: env(TypeCapacity, "m_07H"),
			State:    NodeStateActive,
			GPU: GPUReport{
				Name:        "AMD Radeon 7900 XTX",
				Backend:     "vulkan",
				MemoryModel: MemoryModelDiscrete,
				VRAMTotalMB: 24564,
				VRAMFreeMB:  4100,
			},
			Engine: EngineReport{
				Family:  "llama.cpp",
				Version: "b1234",
				Mode:    EngineModeAttached,
			},
			Bench: map[string]float64{"qwen3-14b-q4_tok_s": 31},
			Models: []ModelSlot{
				{ID: "qwen3-14b-q4", Assurance: AssuranceDeclared, SlotsFree: 2},
			},
			Queue: QueueReport{Depth: 1},
		},
		`{"v":1,"type":"capacity","mid":"m_07H","ts":"2026-12-20T12:00:00Z",
		  "state":"active",
		  "gpu":{"name":"AMD Radeon 7900 XTX","backend":"vulkan",
		         "memory_model":"discrete",
		         "vram_total_mb":24564,"vram_free_mb":4100},
		  "engine":{"family":"llama.cpp","version":"b1234","mode":"attached"},
		  "bench":{"qwen3-14b-q4_tok_s":31},
		  "models":[{"id":"qwen3-14b-q4","assurance":"declared",
		             "slots_free":2}],
		  "queue":{"depth":1}}`,
	},
	{
		"catalog.update §4",
		&CatalogUpdate{
			Envelope:       env(TypeCatalogUpdate, "m_08H"),
			CatalogVersion: 14,
			Signature:      "ed25519:sig",
			Catalog: Catalog{Models: []ModelEntry{{
				ID: "qwen3-14b-q4", Quant: "q4_k_m", Context: 32768,
				Price:   Price{InPer1k: 6, OutPer1k: 60},
				TierMin: "t3",
				Files: []ModelFile{
					{Name: "model-00001-of-00002.gguf", SHA256: "9f2c",
						Bytes: 10485760000, URL: "https://guildhall.example/w/x"},
				},
			}}},
		},
		`{"v":1,"type":"catalog.update","mid":"m_08H","ts":"2026-12-20T12:00:00Z",
		  "catalog_version":14,"signature":"ed25519:sig",
		  "catalog":{"models":[
		    {"id":"qwen3-14b-q4","quant":"q4_k_m","context":32768,
		     "price":{"in_per_1k":6,"out_per_1k":60},
		     "tier_min":"t3",
		     "files":[{"name":"model-00001-of-00002.gguf","sha256":"9f2c",
		               "bytes":10485760000,
		               "url":"https://guildhall.example/w/x"}]}]}}`,
	},
	{
		"job.start §5",
		&JobStart{
			Envelope: env(TypeJobStart, "m_09H"),
			Job:      "j_01H",
			Model:    "qwen3-14b-q4",
			Request: ChatRequest{
				Messages: []ChatMessage{
					{Role: "user", Content: json.RawMessage(`"hi"`)},
				},
				Temperature: ptr(0.7),
				MaxTokens:   ptr(1024),
				Stream:      ptr(true),
			},
		},
		`{"v":1,"type":"job.start","mid":"m_09H","ts":"2026-12-20T12:00:00Z",
		  "job":"j_01H","model":"qwen3-14b-q4",
		  "request":{"messages":[{"role":"user","content":"hi"}],
		             "temperature":0.7,"max_tokens":1024,"stream":true}}`,
	},
	{
		"job.reject §5",
		&JobReject{
			Envelope: env(TypeJobReject, "m_10H"),
			Job:      "j_01H",
			Reason:   CodeOverloaded,
		},
		`{"v":1,"type":"job.reject","mid":"m_10H","ts":"2026-12-20T12:00:00Z",
		  "job":"j_01H","reason":"overloaded"}`,
	},
	{
		"job.cancel §5",
		&JobCancel{Envelope: env(TypeJobCancel, "m_11H"), Job: "j_01H"},
		`{"v":1,"type":"job.cancel","mid":"m_11H","ts":"2026-12-20T12:00:00Z",
		  "job":"j_01H"}`,
	},
	{
		"challenge.dispatch §9",
		&ChallengeDispatch{
			Envelope:  env(TypeChallengeDispatch, "m_21H"),
			Challenge: "ch_01H",
			Model:     "qwen3-14b-q4",
			Signature: "ed25519:9f2c",
			Probes: []ChallengeProbe{
				{
					ID:   "p_profile",
					Kind: ChallengeLogprob,
					Messages: []ChatMessage{
						{
							Role: "user",
							Content: json.RawMessage(
								`"repeat after me: alpha beta"`,
							),
						},
					},
					MaxTokens:   16,
					Temperature: ptr(0.0),
					TopLogprobs: 3,
				},
				{
					ID:   "p_canary",
					Kind: ChallengeCanary,
					Messages: []ChatMessage{
						{Role: "user", Content: json.RawMessage(`"say gamma"`)},
					},
					MaxTokens: 8,
				},
			},
		},
		`{"v":1,"type":"challenge.dispatch","mid":"m_21H","ts":"2026-12-20T12:00:00Z",
		  "challenge":"ch_01H","model":"qwen3-14b-q4","signature":"ed25519:9f2c",
		  "probes":[
			   {"id":"p_profile","kind":"logprob",
				"messages":[{"role":"user","content":"repeat after me: alpha beta"}],
				"max_tokens":16,"temperature":0,"top_logprobs":3},
			   {"id":"p_canary","kind":"canary",
				"messages":[{"role":"user","content":"say gamma"}],
				"max_tokens":8}]}`,
	},
	{
		"challenge.result §9",
		&ChallengeResult{
			Envelope:  env(TypeChallengeResult, "m_22H"),
			Challenge: "ch_01H",
			Model:     "qwen3-14b-q4",
			Probes: []ProbeResult{
				{
					Probe:        "p_profile",
					FinishReason: "stop",
					Logprobs: []TokenLogprob{
						{
							Token:   "alpha",
							Logprob: -0.31,
							Top: []TopLogprob{
								{Token: "Alpha", Logprob: -1.7},
							},
						},
						{Token: " beta", Logprob: -0.08},
					},
					UsageReport: UsageReport{PromptTokens: 9, OutputTokens: 2},
				},
				{
					Probe:        "p_canary",
					FinishReason: "stop",
					Text:         "gamma",
					UsageReport:  UsageReport{PromptTokens: 5, OutputTokens: 1},
				},
				{
					Probe:       "p_dead",
					Error:       "engine returned 503 Service Unavailable",
					UsageReport: UsageReport{},
				},
			},
		},
		`{"v":1,"type":"challenge.result","mid":"m_22H","ts":"2026-12-20T12:00:00Z",
		  "challenge":"ch_01H","model":"qwen3-14b-q4",
		  "probes":[
			   {"probe":"p_profile","finish_reason":"stop",
				"logprobs":[{"token":"alpha","logprob":-0.31,
				  "top":[{"token":"Alpha","logprob":-1.7}]},
				            {"token":" beta","logprob":-0.08}],
				"usage_report":{"prompt_tokens":9,"output_tokens":2}},
			   {"probe":"p_canary","finish_reason":"stop","text":"gamma",
				"usage_report":{"prompt_tokens":5,"output_tokens":1}},
			   {"probe":"p_dead","usage_report":{"prompt_tokens":0,"output_tokens":0},
				"error":"engine returned 503 Service Unavailable"}]}`,
	},
	{
		"stream.delta text §5",
		&StreamDelta{
			Envelope: env(TypeStreamDelta, "m_12H"),
			Job:      "j_01H",
			Text:     "Hello",
		},
		`{"v":1,"type":"stream.delta","mid":"m_12H","ts":"2026-12-20T12:00:00Z",
		  "job":"j_01H","text":"Hello"}`,
	},
	{
		"stream.delta reasoning §5",
		&StreamDelta{
			Envelope:  env(TypeStreamDelta, "m_13H"),
			Job:       "j_01H",
			Reasoning: "thinking",
		},
		`{"v":1,"type":"stream.delta","mid":"m_13H","ts":"2026-12-20T12:00:00Z",
		  "job":"j_01H","reasoning":"thinking"}`,
	},
	{
		"stream.delta tool_call §5",
		&StreamDelta{Envelope: env(TypeStreamDelta, "m_14H"), Job: "j_01H",
			ToolCall: json.RawMessage(`{"id":"call_1","name":"get_weather"}`)},
		`{"v":1,"type":"stream.delta","mid":"m_14H","ts":"2026-12-20T12:00:00Z",
		  "job":"j_01H","tool_call":{"id":"call_1","name":"get_weather"}}`,
	},
	{
		"stream.done §5",
		&StreamDone{
			Envelope:     env(TypeStreamDone, "m_15H"),
			Job:          "j_01H",
			FinishReason: "stop",
			UsageReport:  UsageReport{PromptTokens: 91, OutputTokens: 40},
		},
		`{"v":1,"type":"stream.done","mid":"m_15H","ts":"2026-12-20T12:00:00Z",
		  "job":"j_01H","finish_reason":"stop",
		  "usage_report":{"prompt_tokens":91,"output_tokens":40}}`,
	},
	{
		"stream.error §5",
		&StreamError{Envelope: env(TypeStreamError, "m_16H"), Job: "j_01H",
			Code: CodeEngineError, Message: "engine died"},
		`{"v":1,"type":"stream.error","mid":"m_16H","ts":"2026-12-20T12:00:00Z",
		  "job":"j_01H","code":"engine_error","message":"engine died"}`,
	},
	{
		"error §7",
		&Error{Envelope: env(TypeError, "m_17H"), Code: CodeUnsupportedVersion},
		`{"v":1,"type":"error","mid":"m_17H","ts":"2026-12-20T12:00:00Z",
		  "code":"unsupported_version"}`,
	},
}

func assertWire(t *testing.T, name, want string, msg Message) {
	t.Helper()
	b, err := Marshal(msg)
	if err != nil {
		t.Fatalf("%s: Marshal: %v", name, err)
	}
	var gotV, wantV any
	if err := json.Unmarshal(b, &gotV); err != nil {
		t.Fatalf("%s: marshaled frame is not JSON: %v\nframe: %s", name, err, b)
	}
	if err := json.Unmarshal([]byte(want), &wantV); err != nil {
		t.Fatalf("%s: test bug — want is not JSON: %v", name, err)
	}
	if !reflect.DeepEqual(wantV, gotV) {
		t.Fatalf("%s: wire mismatch:\n got: %s\nwant: %s", name, b, want)
	}
}

func TestWireGolden(t *testing.T) {
	for _, tc := range wireCases {
		assertWire(t, tc.name, tc.want, tc.msg)
	}
}

func TestCapacityMemoryModel(t *testing.T) {
	m, err := Decode(
		[]byte(
			`{"v":1,"type":"capacity","mid":"m_07H","ts":"2026-12-20T12:00:00Z",
		"state":"active",
		"gpu":{"name":"Apple M3 Max","backend":"metal","memory_model":"unified",
		       "vram_total_mb":40960,"vram_free_mb":8192}}`,
		),
	)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	c, ok := m.(*Capacity)
	if !ok {
		t.Fatalf("decoded to %T, want *Capacity", m)
	}
	if c.GPU.MemoryModel != MemoryModelUnified ||
		c.GPU.EffectiveMemoryModel() != MemoryModelUnified {
		t.Fatalf(
			"memory_model = %q, want %q",
			c.GPU.MemoryModel,
			MemoryModelUnified,
		)
	}

	b, err := Marshal(&Capacity{
		Envelope: env(TypeCapacity, "m_07H"),
		State:    NodeStateActive,
		GPU: GPUReport{
			Name:        "Apple M3 Max",
			Backend:     "metal",
			MemoryModel: MemoryModelUnified,
			VRAMTotalMB: 40960,
			VRAMFreeMB:  8192,
		},
	})
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if !strings.Contains(string(b), `"memory_model":"unified"`) {
		t.Fatalf("unified not on the wire: %s", b)
	}

	b, err = Marshal(&Capacity{
		Envelope: env(TypeCapacity, "m_07H"),
		State:    NodeStateActive,
		GPU: GPUReport{
			Name:        "Test GPU",
			Backend:     "cpu",
			VRAMTotalMB: 100,
			VRAMFreeMB:  50,
		},
	})
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if strings.Contains(string(b), "memory_model") {
		t.Fatalf("unset memory_model emitted a value: %s", b)
	}
}

func roundTrip(t *testing.T, name string, msg Message) Message {
	t.Helper()
	b, err := Marshal(msg)
	if err != nil {
		t.Fatalf("%s: Marshal: %v", name, err)
	}
	got, err := Decode(b)
	if err != nil {
		t.Fatalf("%s: Decode: %v", name, err)
	}
	if !reflect.DeepEqual(msg, got) {
		t.Fatalf(
			"%s: round trip mismatch:\n got: %#v\nwant: %#v",
			name,
			got,
			msg,
		)
	}
	return got
}

func TestRoundTrip(t *testing.T) {
	for _, tc := range wireCases {
		roundTrip(t, tc.name, tc.msg)
	}
}

func TestRoundTripUnknown(t *testing.T) {
	frame := []byte(
		`{"v":1,"type":"model.load","mid":"m_18H","ts":"2026-12-20T12:00:00Z",` +
			`"model":"qwen3-14b-q4"}`,
	)
	m, err := Decode(frame)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	u, ok := m.(*Unknown)
	if !ok {
		t.Fatalf("decoded to %T, want *Unknown", m)
	}
	if string(u.Frame) != string(frame) {
		t.Fatalf(
			"payload not kept verbatim:\n got: %s\nwant: %s",
			u.Frame,
			frame,
		)
	}
	b, err := Marshal(m)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if string(b) != string(frame) {
		t.Fatalf(
			"Marshal did not forward the frame verbatim:\n got: %s\nwant: %s",
			b,
			frame,
		)
	}
	got, err := Decode(b)
	if err != nil {
		t.Fatalf("re-Decode: %v", err)
	}
	if !reflect.DeepEqual(m, got) {
		t.Fatalf("round trip mismatch:\n got: %#v\nwant: %#v", got, m)
	}

	future := []byte(
		`{"v":2,"type":"peer","mid":"m_19H","ts":"2026-12-20T12:00:00Z"}`,
	)
	m2, err := Decode(future)
	if err != nil {
		t.Fatalf("Decode future version: %v", err)
	}
	b2, err := Marshal(m2)
	if err != nil {
		t.Fatalf("Marshal future version: %v", err)
	}
	if string(b2) != string(future) {
		t.Fatalf(
			"future-version frame not forwarded verbatim:\n got: %s\nwant: %s",
			b2,
			future,
		)
	}

	cased := []byte(
		`{"v":1,"type":"Job.Start","mid":"m_20H","ts":"2026-12-20T12:00:00Z"}`,
	)
	m3, err := Decode(cased)
	if err != nil {
		t.Fatalf("Decode case-variant type: %v", err)
	}
	if _, ok := m3.(*Unknown); !ok {
		t.Fatalf("case-variant type decoded to %T, want *Unknown", m3)
	}
	b3, err := Marshal(m3)
	if err != nil {
		t.Fatalf("Marshal case-variant type: %v", err)
	}
	if string(b3) != string(cased) {
		t.Fatalf(
			"case-variant type not forwarded verbatim:\n got: %s\nwant: %s",
			b3,
			cased,
		)
	}
}

func TestParseEngineBuild(t *testing.T) {
	cases := map[string]int{
		"llama.cpp b1234":        1234,
		"mock-engine b0":         0,
		"llama.cpp b1234 vulkan": 1234,
		"engine":                 0,
		"engine b":               0,
		"engine bx4":             0,
		"engine b+12":            12,
		"engine B1234":           0,
		"":                       0,
	}
	for identity, want := range cases {
		if got := ParseEngineBuild(identity); got != want {
			t.Errorf("ParseEngineBuild(%q) = %d, want %d", identity, got, want)
		}
	}
}

func TestParseEngineIdentity(t *testing.T) {
	cases := map[string][2]string{
		"llama.cpp b1234": {"llama.cpp", "b1234"},
		"vllm 0.8.5":      {"vllm", "0.8.5"},
		"radiance 1.4":    {"radiance", "1.4"},
		"attached":        {"attached", ""},
		"attached engine": {"attached", "engine"},
		"mock-engine b0":  {"mock-engine", "b0"},
		"engine":          {"engine", ""},
		"  vllm   0.8  ":  {"vllm", "0.8"},
		"":                {"", ""},
		"   ":             {"", ""},
	}
	for identity, want := range cases {
		family, version := ParseEngineIdentity(identity)
		if family != want[0] || version != want[1] {
			t.Errorf("ParseEngineIdentity(%q) = (%q, %q), want (%q, %q)",
				identity, family, version, want[0], want[1])
		}
	}
}

func TestEngineReportEffectiveMode(t *testing.T) {
	if got := (EngineReport{}).EffectiveMode(); got != EngineModeAttached {
		t.Errorf(
			"zero EngineReport mode = %q, want %q",
			got,
			EngineModeAttached,
		)
	}
	for _, mode := range []string{EngineModeAttached} {
		var er EngineReport
		b, err := json.Marshal(
			EngineReport{Family: "vllm", Version: "0.8.5", Mode: mode},
		)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(b, &er); err != nil {
			t.Fatal(err)
		}
		if got := er.EffectiveMode(); got != mode {
			t.Errorf("decoded mode = %q, want %q", got, mode)
		}
	}
}

func TestCapacityEngineWire(t *testing.T) {
	b, err := json.Marshal(&Capacity{
		Envelope: env(TypeCapacity, "m_1H"),
		State:    NodeStateActive,
		Engine:   EngineReport{Family: "vllm", Mode: EngineModeAttached},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(
		string(b),
		`"engine":{"family":"vllm","mode":"attached"}`,
	) {
		t.Errorf("engine object missing or misshaped: %s", b)
	}
	var c Capacity
	if err := json.Unmarshal(
		[]byte(`{"v":1,"type":"capacity","mid":"m_2H",`+
			`"ts":"2026-12-20T12:00:00Z","state":"active"}`),
		&c,
	); err != nil {
		t.Fatal(err)
	}
	if c.Engine.EffectiveMode() != EngineModeAttached {
		t.Errorf(
			"absent engine object mode = %q, want attached",
			c.Engine.EffectiveMode(),
		)
	}
}

// TestModelSlotEffectiveAssurance pins the consumer rule for the
// advertisement's models[].assurance (#84, #536): the explicit rungs
// survive decode, and the shapes a consumer must never read as a
// claim the system no longer mints — the wire's absent (a daemon
// that predates the field, which the N−1 rule read as the retired
// hash rung) and the legacy hash-verified word itself — degrade to
// declared, never into a rank comparison as themselves.
func TestModelSlotEffectiveAssurance(t *testing.T) {
	for _, legacy := range []string{"", AssuranceLegacyHashVerified} {
		ms := ModelSlot{Assurance: legacy}
		if got := ms.EffectiveAssurance(); got != AssuranceDeclared {
			t.Errorf(
				"legacy assurance %q reads as %q, want %q",
				legacy,
				got,
				AssuranceDeclared,
			)
		}
	}
	for _, rung := range []string{
		AssuranceChallengeVerified,
		AssuranceDeclared,
	} {
		var ms ModelSlot
		b, err := json.Marshal(ModelSlot{ID: "m", Assurance: rung})
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(b, &ms); err != nil {
			t.Fatal(err)
		}
		if got := ms.EffectiveAssurance(); got != rung {
			t.Errorf("decoded assurance = %q, want %q", got, rung)
		}
	}

	b, err := json.Marshal(ModelSlot{ID: "m", SlotsFree: 1})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "assurance") {
		t.Errorf("absent assurance leaked onto the wire: %s", b)
	}
}

func TestAssuranceRank(t *testing.T) {
	declared := AssuranceRank(AssuranceDeclared)
	challenge := AssuranceRank(AssuranceChallengeVerified)
	if declared >= challenge {
		t.Errorf(
			"want declared < challenge-verified, got %d < %d",
			declared,
			challenge,
		)
	}
	// The retired hash-verified word is not a rung (#536): it ranks
	// unknown, below every floor, and the degrading readers
	// (EffectiveAssurance, the hub's capacity gate) never reach it
	// through the rank.
	for _, unknown := range []string{
		"",
		"attested",
		"hash-verified",
		"HASH-VERIFIED",
		"hash_verified",
	} {
		if got := AssuranceRank(unknown); got >= 0 {
			t.Errorf(
				"AssuranceRank(%q) = %d, want below every floor",
				unknown,
				got,
			)
		}
	}
}

func challengeSet() *ChallengeDispatch {
	zero := 0.0
	return &ChallengeDispatch{
		Challenge: "ch_1",
		Model:     "mock-8b-q4",
		Probes: []ChallengeProbe{
			{
				ID: "p1", Kind: ChallengeLogprob,
				Messages: []ChatMessage{
					{Role: "user", Content: json.RawMessage(`"profile"`)},
				},
				MaxTokens: 16, Temperature: &zero, TopLogprobs: 3,
			},
			{
				ID: "p2", Kind: ChallengeCanary,
				Messages: []ChatMessage{
					{Role: "user", Content: json.RawMessage(`"canary"`)},
				},
				MaxTokens: 8,
			},
		},
	}
}

func TestValidateChallenge(t *testing.T) {
	if err := ValidateChallenge(challengeSet()); err != nil {
		t.Fatalf("well-formed set refused: %v", err)
	}

	tooMany := challengeSet()
	for i := 0; i <= MaxChallengeProbes; i++ {
		tooMany.Probes = append(tooMany.Probes, ChallengeProbe{
			ID: fmt.Sprintf("extra%d", i), Kind: ChallengeCanary,
			Messages: []ChatMessage{
				{Role: "user", Content: json.RawMessage(`"x"`)},
			},
			MaxTokens: 1,
		})
	}
	if err := ValidateChallenge(tooMany); err == nil {
		t.Error("a set past the probe cap passed")
	}

	cases := []struct {
		name string
		mut  func(d *ChallengeDispatch)
	}{
		{"empty set id", func(d *ChallengeDispatch) { d.Challenge = "" }},
		{"empty model", func(d *ChallengeDispatch) { d.Model = "" }},
		{"no probes", func(d *ChallengeDispatch) { d.Probes = nil }},
		{"empty probe id", func(d *ChallengeDispatch) { d.Probes[0].ID = "" }},
		{
			"duplicate probe id",
			func(d *ChallengeDispatch) { d.Probes[1].ID = d.Probes[0].ID },
		},
		{
			"unknown kind",
			func(d *ChallengeDispatch) { d.Probes[0].Kind = "attention" },
		},
		{
			"no messages",
			func(d *ChallengeDispatch) { d.Probes[0].Messages = nil },
		},
		{
			"zero max_tokens",
			func(d *ChallengeDispatch) { d.Probes[0].MaxTokens = 0 },
		},
		{
			"max_tokens past the cap",
			func(d *ChallengeDispatch) {
				d.Probes[0].MaxTokens = MaxChallengeTokens + 1
			},
		},
		{
			"temperature below the range",
			func(d *ChallengeDispatch) { neg := -0.5; d.Probes[0].Temperature = &neg },
		},
		{
			"temperature above the range",
			func(d *ChallengeDispatch) { big := 2.5; d.Probes[0].Temperature = &big },
		},
		{
			"logprob probe without alternatives",
			func(d *ChallengeDispatch) { d.Probes[0].TopLogprobs = 0 },
		},
		{
			"alternatives past the cap",
			func(d *ChallengeDispatch) {
				d.Probes[0].TopLogprobs = MaxChallengeTopLogprobs + 1
			},
		},
		{
			"canary carrying alternatives",
			func(d *ChallengeDispatch) { d.Probes[1].TopLogprobs = 2 },
		},
		{
			"probe id past the cap",
			func(d *ChallengeDispatch) {
				d.Probes[0].ID = strings.Repeat("i", MaxChallengeIDLen+1)
			},
		},
		{
			"set id past the cap",
			func(d *ChallengeDispatch) {
				d.Challenge = strings.Repeat("c", MaxChallengeIDLen+1)
			},
		},
		{
			"model id past the cap",
			func(d *ChallengeDispatch) {
				d.Model = strings.Repeat("m", MaxChallengeIDLen+1)
			},
		},
	}
	for _, tc := range cases {
		d := challengeSet()
		tc.mut(d)
		if err := ValidateChallenge(d); err == nil {
			t.Errorf("%s: bad set passed", tc.name)
		}
	}
}

func TestChallengeResultFitsOneFrame(t *testing.T) {
	fat := strings.Repeat("tok", 12)
	res := &ChallengeResult{Challenge: "ch_fat", Model: fat}
	for i := 0; i < MaxChallengeProbes; i++ {
		pr := ProbeResult{Probe: fat, FinishReason: "stop"}
		for j := 0; j < MaxChallengeTokens; j++ {
			tl := TokenLogprob{Token: fat, Logprob: -0.123456}
			for k := 0; k < MaxChallengeTopLogprobs; k++ {
				tl.Top = append(
					tl.Top,
					TopLogprob{Token: fat, Logprob: -1.123456},
				)
			}
			pr.Logprobs = append(pr.Logprobs, tl)
		}
		res.Probes = append(res.Probes, pr)
	}
	b, err := json.Marshal(res)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if len(b) >= MaxFrameBytes {
		t.Fatalf(
			"worst-case result frame is %d bytes; the hub reads at most %d",
			len(b),
			MaxFrameBytes,
		)
	}
}
