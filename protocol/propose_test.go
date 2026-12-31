package protocol

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func validProposal() *ModelPropose {
	return &ModelPropose{
		Envelope: Envelope{
			V: Version, Type: TypeModelPropose,
			MID: "m_30H", TS: time.Now().UTC(),
		},
		Model:       "qwen3-14b-q4",
		Quant:       "q4_k_m",
		Context:     32768,
		Engine:      "llama.cpp",
		Params:      14,
		VRAMTotalMB: 24564,
	}
}

func TestValidateModelProposeAccepts(t *testing.T) {
	if err := ValidateModelPropose(validProposal()); err != nil {
		t.Fatalf("valid proposal refused: %v", err)
	}

	// The declared facts are optional with an honest zero (#536):
	// a proposal that states neither params nor VRAM is the
	// member's unstated word, not a malformed frame.
	p := validProposal()
	p.Params = 0
	p.VRAMTotalMB = 0
	if err := ValidateModelPropose(p); err != nil {
		t.Fatalf("unstated facts refused: %v", err)
	}
}

func TestValidateModelProposeRefuses(t *testing.T) {
	cases := map[string]func(*ModelPropose){
		"empty model": func(p *ModelPropose) { p.Model = "" },
		"oversize id": func(p *ModelPropose) {
			p.Model = strings.Repeat("x", 200)
		},
		"empty quant":     func(p *ModelPropose) { p.Quant = "" },
		"empty engine":    func(p *ModelPropose) { p.Engine = "" },
		"zero context":    func(p *ModelPropose) { p.Context = 0 },
		"negative params": func(p *ModelPropose) { p.Params = -1 },
		"negative vram":   func(p *ModelPropose) { p.VRAMTotalMB = -1 },
	}
	for name, breakIt := range cases {
		p := validProposal()
		breakIt(p)
		if err := ValidateModelPropose(p); err == nil {
			t.Errorf("%s: accepted a malformed proposal", name)
		}
	}
}

func TestValidateModelProposeNil(t *testing.T) {
	if err := ValidateModelPropose(nil); err == nil {
		t.Fatal("a nil proposal validated")
	}
}

// TestModelProposeIgnoresLegacyBytes pins the frame's ignore-unknown
// half of the byte contract's removal (#536): an old daemon's
// measured shape — container, files, a digest beside the model —
// decodes as the declared facts alone, its byte fields dropped at
// decode, so a new hall never queues a manifest from a legacy frame.
func TestModelProposeIgnoresLegacyBytes(t *testing.T) {
	b := []byte(
		`{"v":1,"type":"model.propose","mid":"m_1",` +
			`"ts":"2026-12-20T12:00:00Z",` +
			`"model":"m-q4","container":"gguf","quant":"q4_0",` +
			`"context":8192,"engine":"llama.cpp",` +
			`"files":[{"name":"m.gguf","sha256":"` +
			strings.Repeat("a", 64) + `","bytes":1}],` +
			`"digest":"sha256:abc"}`,
	)
	got, err := Decode(b)
	if err != nil {
		t.Fatalf("legacy proposal refused at decode: %v", err)
	}
	p, ok := got.(*ModelPropose)
	if !ok {
		t.Fatalf("legacy proposal decoded to %T", got)
	}
	if p.Model != "m-q4" || p.Quant != "q4_0" || p.Context != 8192 ||
		p.Engine != "llama.cpp" {
		t.Fatalf("legacy proposal lost its declared facts: %+v", p)
	}
	if err := ValidateModelPropose(p); err != nil {
		t.Fatalf("legacy proposal refused at validation: %v", err)
	}
}

func TestModelProposeRoundTrip(t *testing.T) {
	p := validProposal()
	b, err := Marshal(p)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var envelopeOnly struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(b, &envelopeOnly); err != nil {
		t.Fatalf("wire bytes are not JSON: %v", err)
	}
	if envelopeOnly.Type != TypeModelPropose {
		t.Fatalf("wire type = %q, want %q", envelopeOnly.Type, TypeModelPropose)
	}
	got, err := Decode(b)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	mp, ok := got.(*ModelPropose)
	if !ok {
		t.Fatalf("decode gave %T, want *ModelPropose", got)
	}
	if mp.Model != p.Model || mp.Quant != p.Quant ||
		mp.Context != p.Context ||
		mp.Engine != p.Engine || mp.Params != p.Params ||
		mp.VRAMTotalMB != p.VRAMTotalMB {
		t.Fatalf("round trip lost fields: %+v", mp)
	}
}

func TestModelDropRoundTrip(t *testing.T) {
	d := &ModelDrop{
		Envelope: Envelope{
			V: Version, Type: TypeModelDrop, MID: "m_1",
			TS: time.Now().UTC(),
		},
		Model: "qwen3-14b-q4",
	}
	b, err := Marshal(d)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var envelopeOnly struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(b, &envelopeOnly); err != nil {
		t.Fatalf("wire bytes are not JSON: %v", err)
	}
	if envelopeOnly.Type != TypeModelDrop {
		t.Fatalf("wire type = %q, want %q", envelopeOnly.Type, TypeModelDrop)
	}
	got, err := Decode(b)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	md, ok := got.(*ModelDrop)
	if !ok {
		t.Fatalf("decode gave %T, want *ModelDrop", got)
	}
	if md.Model != d.Model {
		t.Fatalf("round trip lost the model: %+v", md)
	}
	if err := ValidateModelDrop(md); err != nil {
		t.Fatalf("the round-tripped directive does not validate: %v", err)
	}
}

func TestValidateModelDropRefuses(t *testing.T) {
	if err := ValidateModelDrop(nil); err == nil {
		t.Fatal("a nil directive was accepted")
	}
	if err := ValidateModelDrop(&ModelDrop{}); err == nil {
		t.Fatal("an empty model id was accepted")
	}
	if err := ValidateModelDrop(&ModelDrop{
		Model: strings.Repeat("x", MaxProposalIDLen+1),
	}); err == nil {
		t.Fatal("an over-long model id was accepted")
	}
}
