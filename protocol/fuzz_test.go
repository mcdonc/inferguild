package protocol

// Fuzz targets for the wire parsers (issue #291). Every frame the
// hall receives from a node passes through Decode and the message
// unmarshalers, so the invariant each target pins is the receiver's
// whole contract: a frame comes back as an error or a well-formed
// message, never a panic. The seed corpora run with the suite; CI
// runs each target through a short mutation pass.

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

// Seed frames: one per registered wire type, plus the shapes a
// hostile peer sends — no type, a wrongly-typed field, malformed
// JSON, and a frame of a type this build does not know. The digest
// is 64 hex characters because the catalog gates read it that way;
// Decode itself only routes on the envelope.
var (
	fuzzDigest = strings.Repeat("a", 64)

	fuzzHello = `{"v":1,"type":"hello","mid":"m1","ts":"2025-01-01T00:00:00Z",` +
		`"node_id":"node-1","token":"mt_seed",` +
		`"daemon":{"name":"guild","version":"dev","engine":"llama.cpp b1234",` +
		`"os":"linux"}}`

	fuzzWelcome = `{"v":1,"type":"welcome","mid":"m2",` +
		`"ts":"2025-01-01T00:00:00Z",` +
		`"heartbeat_s":30,"catalog_version":1,` +
		`"server_time":"2025-01-01T00:00:00Z"}`

	fuzzCapacity = `{"v":1,"type":"capacity","mid":"m3",` +
		`"ts":"2025-01-01T00:00:00Z",` +
		`"state":"active","gpu":{"name":"rx9700","backend":"cuda12",` +
		`"memory_model":"discrete","vram_total_mb":24576,"vram_free_mb":8192},` +
		`"engine":{"family":"llama.cpp","version":"b1234","mode":"attached"},` +
		`"bench":{"mock-8b-q4_tok_s":41.5},"models":[{"id":"mock-8b-q4",` +
		`"digest":"` + fuzzDigest + `",` +
		`"assurance":"hash-verified","slots_free":2}],` +
		`"queue":{"depth":0},"tiers":["t1","t2"]}`

	fuzzJobStart = `{"v":1,"type":"job.start","mid":"m4",` +
		`"ts":"2025-01-01T00:00:00Z",` +
		`"job":"job-1","model":"mock-8b-q4","tier":"t1",` +
		`"request":{"messages":[{"role":"user","content":"hello guild"}],` +
		`"temperature":0.7,"max_completion_tokens":64,"stream":false,` +
		`"custom":{"nested":[1,2,3]}}}`

	fuzzJobReject = `{"v":1,"type":"job.reject","mid":"m5",` +
		`"ts":"2025-01-01T00:00:00Z",` +
		`"job":"job-1","reason":"overloaded"}`

	fuzzJobCancel = `{"v":1,"type":"job.cancel","mid":"m6",` +
		`"ts":"2025-01-01T00:00:00Z",` +
		`"job":"job-1"}`

	fuzzChallengeDispatch = `{"v":1,"type":"challenge.dispatch","mid":"m7",` +
		`"ts":"2025-01-01T00:00:00Z","challenge":"chal-1","model":"mock-8b-q4",` +
		`"signature":"ed25519:seed","probes":[{"id":"p1","kind":"logprob",` +
		`"messages":[{"role":"user","content":"say ok"}],` +
		`"max_tokens":8,"temperature":0,"top_logprobs":3}]}`

	fuzzChallengeResult = `{"v":1,"type":"challenge.result","mid":"m8",` +
		`"ts":"2025-01-01T00:00:00Z","challenge":"chal-1","model":"mock-8b-q4",` +
		`"probes":[{"probe":"p1","finish_reason":"stop","text":"ok",` +
		`"logprobs":[{"token":"ok","logprob":-0.25,"top":[{"token":"ok",` +
		`"logprob":-0.25}]}],"usage_report":{"prompt_tokens":9,"output_tokens":2},` +
		`"error":""}]}`

	fuzzModelPropose = `{"v":1,"type":"model.propose","mid":"m9",` +
		`"ts":"2025-01-01T00:00:00Z","model":"mock-8b-q4","container":"gguf",` +
		`"quant":"q4_0","context":8192,"engine":"llama.cpp",` +
		`"files":[{"name":"mock-8b-q4.gguf","sha256":"` + fuzzDigest + `",` +
		`"bytes":12345}]}`

	fuzzStreamDelta = `{"v":1,"type":"stream.delta","mid":"m10",` +
		`"ts":"2025-01-01T00:00:00Z","job":"job-1","text":"ok",` +
		`"reasoning":"","tool_call":null}`

	fuzzStreamDone = `{"v":1,"type":"stream.done","mid":"m11",` +
		`"ts":"2025-01-01T00:00:00Z","job":"job-1","finish_reason":"stop",` +
		`"usage_report":{"prompt_tokens":9,"output_tokens":2,` +
		`"cached_prompt_tokens":4}}`

	fuzzStreamError = `{"v":1,"type":"stream.error","mid":"m12",` +
		`"ts":"2025-01-01T00:00:00Z","job":"job-1","code":"engine_error",` +
		`"message":"the engine died"}`

	fuzzProtoError = `{"v":1,"type":"error","mid":"m13",` +
		`"ts":"2025-01-01T00:00:00Z",` +
		`"code":"bad_message","message":"the frame is malformed"}`

	// A frame of a type this build does not know: it decodes to
	// *Unknown, the forward-compatibility path.
	fuzzUnknownType = `{"v":2,"type":"model.load","mid":"m14",` +
		`"ts":"2025-01-01T00:00:00Z","path":"/models/x"}`

	// A frame with no type at all.
	fuzzNoType = `{"v":1,"mid":"m15","ts":"2025-01-01T00:00:00Z"}`
)

// FuzzDecode throws arbitrary bytes at the frame decoder. Every
// WebSocket frame a hall receives passes through it, so the
// invariant is the receiver's whole contract: an error or a
// well-formed message, never a panic. A decoded *Unknown re-emits
// its frame verbatim — the relay's fidelity guarantee.
func FuzzDecode(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte(`{}`))
	f.Add([]byte(`null`))
	f.Add([]byte(`[1,2]`))
	f.Add([]byte(`"frame"`))
	f.Add([]byte(`{"v":1,"type":`))
	f.Add([]byte(`{"v":"one","type":"hello","mid":"m","ts":"x"}`))
	f.Add([]byte(fuzzNoType))
	f.Add([]byte(fuzzHello))
	f.Add([]byte(fuzzWelcome))
	f.Add([]byte(fuzzCapacity))
	f.Add([]byte(fuzzJobStart))
	f.Add([]byte(fuzzJobReject))
	f.Add([]byte(fuzzJobCancel))
	f.Add([]byte(fuzzChallengeDispatch))
	f.Add([]byte(fuzzChallengeResult))
	f.Add([]byte(fuzzModelPropose))
	f.Add([]byte(fuzzStreamDelta))
	f.Add([]byte(fuzzStreamDone))
	f.Add([]byte(fuzzStreamError))
	f.Add([]byte(fuzzProtoError))
	f.Add([]byte(fuzzUnknownType))
	f.Fuzz(func(t *testing.T, b []byte) {
		msg, err := Decode(b)
		if (err != nil) != (msg == nil) {
			t.Fatalf("Decode(%q) = (%v, %v): exactly one of message "+
				"and error must be nil", b, msg, err)
		}
		if err != nil {
			return
		}
		// A decoded frame re-encodes or is refused by name — never
		// a panic. Marshal is the sender-side gate: a wire frame
		// can decode and still fail it (a version the sender would
		// not emit, an empty mid), and the refusal is a sentence.
		// A decoded *Unknown that re-encodes does so verbatim —
		// the relay's fidelity.
		out, err := Marshal(msg)
		if err != nil {
			return
		}
		if _, ok := msg.(*Unknown); ok && !bytes.Equal(out, b) {
			t.Fatalf("Marshal of decoded Unknown gave %q, frame was %q",
				out, b)
		}
	})
}

// Seed bodies for the chat-request unmarshaler: the known fields,
// the max_completion_tokens alias in its shapes, case variants,
// preserved unknown fields, and the invalid shapes the type's docs
// pin.
func FuzzChatRequestUnmarshal(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte(`null`))
	f.Add([]byte(`{}`))
	f.Add([]byte(`{"messages":[]}`))
	f.Add([]byte(`{"messages":null}`))
	f.Add([]byte(`{"messages":[null]}`))
	f.Add([]byte(`{"messages":[{}]}`))
	f.Add([]byte(`{"temperature":0.7}`))
	f.Add([]byte(`{"Temperature":0.7}`))
	f.Add([]byte(`{"max_tokens":64}`))
	f.Add([]byte(`{"MAX_TOKENS":64}`))
	f.Add([]byte(`{"max_completion_tokens":64}`))
	f.Add([]byte(`{"Max_Completion_Tokens":64}`))
	f.Add([]byte(`{"max_tokens":5,"max_completion_tokens":10}`))
	f.Add([]byte(`{"max_completion_tokens":"64"}`))
	f.Add([]byte(`{"max_completion_tokens":null}`))
	f.Add([]byte(`{"max_completion_tokens":1.5}`))
	f.Add([]byte(`{"max_completion_tokens":64,"MAX_COMPLETION_TOKENS":32}`))
	f.Add([]byte(`{"stream":true}`))
	f.Add([]byte(`{"stream":null}`))
	f.Add([]byte(`{"custom":{"nested":[1,2,3]},"extra":"x"}`))
	f.Add([]byte(`{"messages":[{"role":"user","content":"hi",` +
		`"tool_calls":[{"id":"c1","type":"function"}],"name":"u"}]}`))
	f.Add([]byte(`{"messages":[{"content":[` +
		`{"type":"text","text":"hi"},{"type":"image_url"}]}]}`))
	f.Add([]byte(`[1,2]`))
	f.Add([]byte(`"body"`))
	f.Add([]byte(`{"messages":`))
	f.Fuzz(func(t *testing.T, b []byte) {
		var r ChatRequest
		if err := json.Unmarshal(b, &r); err != nil {
			return
		}
		// The alias never survives into the preserved set: a
		// relay re-emitting it beside max_tokens hands the
		// engine two words for one field (#212).
		for name := range r.unknown {
			if strings.EqualFold(name, maxTokensAlias) {
				t.Fatalf("alias %q survived absorption in %q", name, b)
			}
		}
		// The re-emit is byte-stable: decoding the emitted bytes
		// and emitting again reproduces them exactly.
		out, err := json.Marshal(&r)
		if err != nil {
			t.Fatalf("Marshal(ChatRequest %q) failed: %v", b, err)
		}
		var r2 ChatRequest
		if err := json.Unmarshal(out, &r2); err != nil {
			t.Fatalf("re-decode of emitted request %s failed: %v", out, err)
		}
		out2, err := json.Marshal(&r2)
		if err != nil {
			t.Fatalf("re-marshal of %s failed: %v", out, err)
		}
		if !bytes.Equal(out, out2) {
			t.Fatalf("emit not byte-stable: %s vs %s", out, out2)
		}
	})
}

// FuzzChatMessageUnmarshal feeds the message unmarshaler the same
// way: known fields, preserved uninterpreted fields, and the
// invalid shapes. The re-emit is byte-stable.
func FuzzChatMessageUnmarshal(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte(`null`))
	f.Add([]byte(`{}`))
	f.Add([]byte(`{"role":"user"}`))
	f.Add([]byte(`{"role":"USER"}`))
	f.Add([]byte(`{"role":"","content":""}`))
	f.Add([]byte(`{"content":null}`))
	f.Add([]byte(`{"content":"text"}`))
	f.Add([]byte(`{"content":[1,"two",null,{"three":true}]}`))
	f.Add([]byte(`{"role":"assistant","content":"hi",` +
		`"tool_calls":[{"id":"c1","function":{"name":"f","arguments":"{}"}}],` +
		`"name":"assistant","tool_call_id":"tc1"}`))
	f.Add([]byte(`{"Content":"folded"}`))
	f.Add([]byte(`{"Role":"user"}`))
	f.Add([]byte(`[1,2]`))
	f.Add([]byte(`"msg"`))
	f.Add([]byte(`{"role":`))
	f.Fuzz(func(t *testing.T, b []byte) {
		var m ChatMessage
		if err := json.Unmarshal(b, &m); err != nil {
			return
		}
		out, err := json.Marshal(&m)
		if err != nil {
			t.Fatalf("Marshal(ChatMessage %q) failed: %v", b, err)
		}
		var m2 ChatMessage
		if err := json.Unmarshal(out, &m2); err != nil {
			t.Fatalf("re-decode of emitted message %s failed: %v", out, err)
		}
		out2, err := json.Marshal(&m2)
		if err != nil {
			t.Fatalf("re-marshal of %s failed: %v", out, err)
		}
		if !bytes.Equal(out, out2) {
			t.Fatalf("emit not byte-stable: %s vs %s", out, out2)
		}
	})
}

// FuzzSplitUnknown feeds the known-field splitter directly — the
// unmarshalers' shared machinery. A parsed object yields the
// preserved set, nil or non-empty, with no key that folds onto a
// known field; a body that is not an object yields an error, never
// a panic.
func FuzzSplitUnknown(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte(`null`))
	f.Add([]byte(`{}`))
	f.Add([]byte(`{"messages":[],"temperature":1,"x":1}`))
	f.Add([]byte(`{"MESSAGES":[],"Temperature":1,"X":1}`))
	f.Add([]byte(`{"role":"user","content":"hi","extra":true}`))
	f.Add([]byte(`{"max_completion_tokens":5}`))
	f.Add([]byte(`[1,2]`))
	f.Add([]byte(`"body"`))
	f.Add([]byte(`{"k":`))
	f.Fuzz(func(t *testing.T, b []byte) {
		for _, known := range []map[string]bool{
			knownRequestFields, knownMessageFields,
		} {
			fields, err := splitUnknown(b, known)
			if err != nil {
				continue
			}
			if fields != nil && len(fields) == 0 {
				t.Fatalf("splitUnknown(%q) returned an empty non-nil map", b)
			}
			for name := range fields {
				if matchesKnown(name, known) {
					t.Fatalf("known field %q survived the split of %q", name, b)
				}
			}
		}
	})
}

// FuzzAbsorbMaxTokensAlias feeds the alias absorber directly. After
// absorption the alias word is gone from the preserved set in every
// case variant, and a ceiling the absorber sets is one of the set's
// own plain numbers — never a fabricated one.
func FuzzAbsorbMaxTokensAlias(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte(`null`))
	f.Add([]byte(`{}`))
	f.Add([]byte(`{"max_completion_tokens":64}`))
	f.Add([]byte(`{"MAX_COMPLETION_TOKENS":64}`))
	f.Add([]byte(`{"max_completion_tokens":"64"}`))
	f.Add([]byte(`{"max_completion_tokens":null}`))
	f.Add([]byte(`{"max_completion_tokens":1.5}`))
	f.Add([]byte(`{"max_completion_tokens":64,"Max_Completion_Tokens":32}`))
	f.Add([]byte(`{"max_completion_tokens":9223372036854775808}`))
	f.Add([]byte(`[1,2]`))
	f.Add([]byte(`{"k":`))
	f.Fuzz(func(t *testing.T, b []byte) {
		var unknown map[string]json.RawMessage
		if err := json.Unmarshal(b, &unknown); err != nil {
			return
		}
		// The ceilings the set offers: plain numbers the absorber
		// may pick up. A null or a malformed value is not one —
		// the absorber's own rules, mirrored here.
		var offered []int
		for name := range unknown {
			if !strings.EqualFold(name, maxTokensAlias) {
				continue
			}
			var v int
			if err := json.Unmarshal(unknown[name], &v); err != nil ||
				strings.TrimSpace(string(unknown[name])) == "null" {
				continue
			}
			offered = append(offered, v)
		}
		r := &ChatRequest{}
		absorbMaxTokensAlias(r, unknown)
		for name := range unknown {
			if strings.EqualFold(name, maxTokensAlias) {
				t.Fatalf("alias %q survived absorption", name)
			}
		}
		// The ceiling the absorber set is one of the set's own
		// plain numbers: it never fabricates one, and never keeps
		// a malformed one.
		if r.MaxTokens != nil {
			found := false
			for _, v := range offered {
				if *r.MaxTokens == v {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("MaxTokens = %d, not one of the offered %v",
					*r.MaxTokens, offered)
			}
		}
	})
}

// FuzzMergeUnknown feeds the re-emitter directly. A body that parses
// as a preserved set merges into a body that parses as an object,
// and the merged output is an object carrying every preserved key
// and value.
func FuzzMergeUnknown(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte(`null`))
	f.Add([]byte(`{}`))
	f.Add([]byte(`{"x":1}`))
	f.Add([]byte(`{"x":{"nested":[1,2]},"y":"str"}`))
	f.Add([]byte(`[1,2]`))
	f.Add([]byte(`{"k":`))
	f.Fuzz(func(t *testing.T, b []byte) {
		var unknown map[string]json.RawMessage
		if err := json.Unmarshal(b, &unknown); err != nil {
			return
		}
		out, err := mergeUnknown(b, unknown)
		if err != nil {
			t.Fatalf("mergeUnknown(%q) failed: %v", b, err)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(out, &fields); err != nil {
			t.Fatalf("merged output %s is not a JSON object: %v", out, err)
		}
		for name, v := range unknown {
			got, ok := fields[name]
			if !ok {
				t.Fatalf("merged output lost key %q of %q", name, b)
			}
			// The value survives as a JSON value, not necessarily
			// byte for byte: the merge re-encodes through
			// encoding/json, which escapes <, >, and & in the
			// re-emitted bytes. Comparing the values' encodings
			// pins the JSON, not the bytes.
			gb, err := json.Marshal(got)
			if err != nil {
				t.Fatalf("re-encode of merged key %q failed: %v", name, err)
			}
			vb, err := json.Marshal(v)
			if err != nil {
				t.Fatalf("re-encode of seed key %q failed: %v", name, err)
			}
			if !bytes.Equal(gb, vb) {
				t.Fatalf("merged output changed key %q of %q", name, b)
			}
		}
	})
}

// FuzzValidateChallenge feeds the challenge-set validator. Both
// ends run it — the guildhall before it signs, the daemon on
// arrival — so a panic here is a remote crash. A decoded dispatch
// either validates or is refused by name.
func FuzzValidateChallenge(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte(`null`))
	f.Add([]byte(`{}`))
	f.Add([]byte(fuzzChallengeDispatch))
	f.Add([]byte(`{"challenge":"","model":"m","probes":[]}`))
	f.Add([]byte(`{"challenge":"c","model":"","probes":[]}`))
	f.Add([]byte(`{"challenge":"c","model":"m","probes":[]}`))
	f.Add([]byte(`{"challenge":"c","model":"m","probes":` +
		`[{"id":"p1","kind":"nope","messages":[{"role":"user","content":"x"}],` +
		`"max_tokens":1}]}`))
	f.Add([]byte(`{"challenge":"c","model":"m","probes":` +
		`[{"id":"p1","kind":"canary","messages":[{"role":"user","content":"x"}],` +
		`"max_tokens":1,"top_logprobs":2}]}`))
	f.Add([]byte(`{"challenge":"c","model":"m","probes":` +
		`[{"id":"p1","kind":"logprob","messages":[],"max_tokens":1,` +
		`"top_logprobs":1}]}`))
	f.Add([]byte(`{"challenge":"c","model":"m","probes":` +
		`[{"id":"p1","kind":"logprob","messages":[{"role":"user","content":"x"}],` +
		`"max_tokens":0,"top_logprobs":1},{"id":"p1","kind":"logprob",` +
		`"messages":[{"role":"user","content":"x"}],"max_tokens":1,` +
		`"top_logprobs":1}]}`))
	f.Add([]byte(`{"challenge":`))
	f.Fuzz(func(t *testing.T, b []byte) {
		var d ChallengeDispatch
		if err := json.Unmarshal(b, &d); err != nil {
			return
		}
		// The refusal is a sentence, not a crash.
		_ = ValidateChallenge(&d)
	})
}

// FuzzValidateModelPropose feeds the proposal validator the hub runs
// on arrival (internal/hub/session.go). Proposals come from
// untrusted daemons, so the invariant matches the challenge's: a
// refusal is a sentence, not a crash.
func FuzzValidateModelPropose(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte(`null`))
	f.Add([]byte(`{}`))
	f.Add([]byte(fuzzModelPropose))
	f.Add([]byte(`{"model":"","quant":"","container":"","context":0,` +
		`"engine":"","files":[]}`))
	f.Add([]byte(`{"model":"m","quant":"q","container":"gguf","context":-1,` +
		`"engine":"e","files":[{"name":"m.gguf","sha256":"` + fuzzDigest + `",` +
		`"bytes":1}]}`))
	f.Add([]byte(`{"model":"m","quant":"q","container":"nope","context":1,` +
		`"engine":"e","files":[]}`))
	f.Add([]byte(`{"model":`))
	f.Fuzz(func(t *testing.T, b []byte) {
		var p ModelPropose
		if err := json.Unmarshal(b, &p); err != nil {
			return
		}
		// The refusal is a sentence, not a crash.
		_ = ValidateModelPropose(&p)
	})
}
