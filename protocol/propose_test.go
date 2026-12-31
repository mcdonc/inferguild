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
		Model:     "qwen3-14b-q4",
		Container: ContainerGGUF,
		Quant:     "q4_k_m",
		Context:   32768,
		Engine:    "llama.cpp",
		Files: []ModelFile{
			{Name: "qwen3-14b-q4.gguf", SHA256: strings.Repeat("a", 64), Bytes: 1000},
		},
	}
}

func TestValidateModelProposeAccepts(t *testing.T) {
	if err := ValidateModelPropose(validProposal()); err != nil {
		t.Fatalf("valid proposal refused: %v", err)
	}

	p := validProposal()
	p.Container = ContainerSafetensors
	p.Files = []ModelFile{
		{
			Name:   "model.safetensors.index.json",
			SHA256: strings.Repeat("b", 64),
			Bytes:  10,
		},
		{
			Name:   "model-00001-of-00002.safetensors",
			SHA256: strings.Repeat("c", 64),
			Bytes:  20,
		},
	}
	if err := ValidateModelPropose(p); err != nil {
		t.Fatalf("valid safetensors proposal refused: %v", err)
	}

	for _, tc := range []struct{ container, marker string }{
		{ContainerEXL2, ""},
		{ContainerEXL3, MarkerEXL3},
		{ContainerNVFP4, MarkerNVFP4},
	} {
		p := validProposal()
		p.Container = tc.container
		p.Files = []ModelFile{
			{
				Name:   "model.safetensors.index.json",
				SHA256: strings.Repeat("b", 64),
				Bytes:  10,
			},
			{
				Name:   "output.safetensors",
				SHA256: strings.Repeat("c", 64),
				Bytes:  20,
			},
		}
		if tc.marker != "" {
			p.Files = append(p.Files, ModelFile{
				Name:   tc.marker,
				SHA256: strings.Repeat("d", 64),
				Bytes:  5,
			})
		}
		if err := ValidateModelPropose(p); err != nil {
			t.Fatalf("valid %s proposal refused: %v", tc.container, err)
		}
	}

	p = validProposal()
	p.Container = ContainerNVFP4
	p.Files = []ModelFile{
		{Name: "MODEL.SAFETENSORS", SHA256: strings.Repeat("b", 64), Bytes: 10},
		{Name: "HF_QUANT_CONFIG.JSON", SHA256: strings.Repeat("d", 64), Bytes: 5},
	}
	if err := ValidateModelPropose(p); err != nil {
		t.Fatalf("a mixed-case nvfp4 set was refused: %v", err)
	}
}

func TestValidateModelProposeRefuses(t *testing.T) {
	cases := map[string]func(*ModelPropose){
		"empty model":   func(p *ModelPropose) { p.Model = "" },
		"oversize id":   func(p *ModelPropose) { p.Model = strings.Repeat("x", 200) },
		"empty quant":   func(p *ModelPropose) { p.Quant = "" },
		"empty engine":  func(p *ModelPropose) { p.Engine = "" },
		"zero context":  func(p *ModelPropose) { p.Context = 0 },
		"bad container": func(p *ModelPropose) { p.Container = "onnx" },
		"two gguf": func(p *ModelPropose) {
			p.Files = append(p.Files, p.Files[0])
		},
		"no files": func(p *ModelPropose) { p.Files = nil },
		"path separator": func(p *ModelPropose) {
			p.Files[0].Name = "a/b.gguf"
		},
		"directory alias": func(p *ModelPropose) {
			p.Files[0].Name = ".."
		},
		"bad sha256": func(p *ModelPropose) {
			p.Files[0].SHA256 = "zz"
		},
		"zero bytes": func(p *ModelPropose) { p.Files[0].Bytes = 0 },
		"nvfp4 without marker": func(p *ModelPropose) {
			p.Container = ContainerNVFP4
			p.Files = []ModelFile{
				{Name: "model.safetensors", SHA256: strings.Repeat("a", 64), Bytes: 1000},
			}
		},
		"exl3 without marker": func(p *ModelPropose) {
			p.Container = ContainerEXL3
			p.Files = []ModelFile{
				{Name: "model.safetensors", SHA256: strings.Repeat("a", 64), Bytes: 1000},
			}
		},
		"nvfp4 marker only": func(p *ModelPropose) {
			p.Container = ContainerNVFP4
			p.Files = []ModelFile{
				{Name: MarkerNVFP4, SHA256: strings.Repeat("a", 64), Bytes: 1000},
			}
		},
		"safetensors without files": func(p *ModelPropose) {
			p.Container = ContainerSafetensors
			p.Files = nil
		},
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

// TestValidateModelProposeDeclaredLane pins the appliance lane
// (#481): a proposal with no container and no files is valid. The
// absence of files is the appliance provenance. A declared proposal
// that carries files is malformed.
func TestValidateModelProposeDeclaredLane(t *testing.T) {
	p := validProposal()
	p.Container = ""
	p.Files = nil
	if err := ValidateModelPropose(p); err != nil {
		t.Fatalf("a declared proposal was refused: %v", err)
	}

	p = validProposal()
	p.Container = ""
	if err := ValidateModelPropose(p); err == nil {
		t.Fatal("a declared proposal carrying files was accepted")
	}
}

func TestValidateModelProposeNil(t *testing.T) {
	if err := ValidateModelPropose(nil); err == nil {
		t.Fatal("a nil proposal validated")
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
	if mp.Model != p.Model || mp.Container != p.Container ||
		mp.Quant != p.Quant || mp.Context != p.Context ||
		mp.Engine != p.Engine || mp.Params != p.Params ||
		mp.VRAMTotalMB != p.VRAMTotalMB {
		t.Fatalf("round trip lost fields: %+v", mp)
	}
	if len(mp.Files) != 1 || mp.Files[0].Name != p.Files[0].Name ||
		mp.Files[0].SHA256 != p.Files[0].SHA256 ||
		mp.Files[0].Bytes != p.Files[0].Bytes {
		t.Fatalf("round trip lost the measured set: %+v", mp.Files)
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
