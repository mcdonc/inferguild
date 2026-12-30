package propose

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/mcdonc/inferguild/guild/internal/verify"
	"github.com/mcdonc/inferguild/protocol"
)

func lane(id, container, dir string) Lane {
	return Lane{
		ID:        id,
		Container: container,
		Path:      dir,
		Quant:     "q4_k_m",
		Context:   32768,
	}
}

func writeFile(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	if err := os.WriteFile(
		filepath.Join(dir, name), []byte(body), 0o644,
	); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
}

// sent is the fake Sender. CatalogChanged's scan runs on its own
// goroutine while the test reads frames and may flip the failure
// mode; every post-construction access takes mu.
type sent struct {
	mu     sync.Mutex
	frames []*protocol.ModelPropose
	fail   error
}

func sender(s *sent) Sender {
	return func(p *protocol.ModelPropose) error {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.fail != nil {
			return s.fail
		}
		s.frames = append(s.frames, p)
		return nil
	}
}

// setFail flips the sender's failure mode. It takes mu because a
// test may flip the mode while a scan goroutine is running.
func (s *sent) setFail(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fail = err
}

// count reports how many frames the sender has taken.
func (s *sent) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.frames)
}

// snapshot copies the frames taken so far.
func (s *sent) snapshot() []*protocol.ModelPropose {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.frames)
}

// newProposer builds a proposer over the fake sender — the test
// drives scan() directly, synchronously, the way the poke's
// goroutine would.
func newProposer(
	t *testing.T,
	lanes []Lane,
	cataloged map[string]protocol.ModelEntry,
	s *sent,
) *Proposer {
	t.Helper()
	return New(Config{
		Lanes:  lanes,
		Engine: "llama.cpp",
		Cataloged: func(model string) (protocol.ModelEntry, bool) {
			e, ok := cataloged[model]
			return e, ok
		},
		Send: sender(s),
	})
}

func TestProposesMeasuredContainer(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "qwen3-14b-q4.gguf", "weights-bytes")
	s := &sent{}
	p := newProposer(t, []Lane{lane("qwen3-14b-q4", "gguf", dir)},
		map[string]protocol.ModelEntry{}, s)
	p.scan()
	if s.count() != 1 {
		t.Fatalf("sent %d proposals, want 1", s.count())
	}
	d := s.snapshot()[0]
	if d.Model != "qwen3-14b-q4" || d.Container != "gguf" ||
		d.Quant != "q4_k_m" || d.Context != 32768 ||
		d.Engine != "llama.cpp" {
		t.Fatalf("draft lost its fields: %+v", d)
	}
	if len(d.Files) != 1 {
		t.Fatalf("draft carries %d files, want 1", len(d.Files))
	}
	sum, _ := verify.HashFile(filepath.Join(dir, "qwen3-14b-q4.gguf"))
	if d.Files[0].SHA256 != sum ||
		d.Files[0].Bytes != int64(len("weights-bytes")) {
		t.Fatalf("draft's measurement is wrong: %+v", d.Files[0])
	}
	if err := protocol.ValidateModelPropose(d); err != nil {
		t.Fatalf("draft is not wire-clean: %v", err)
	}
}

// TestProposesDeclaredLane pins the appliance lane (#481): a lane
// with no container and no path proposes the declared facts and no
// files.
func TestProposesDeclaredLane(t *testing.T) {
	l := Lane{ID: "appliance", Quant: "q4_0", Context: 8192}
	s := &sent{}
	p := newProposer(t, []Lane{l}, map[string]protocol.ModelEntry{}, s)
	p.scan()
	if s.count() != 1 {
		t.Fatalf("sent %d proposals, want 1", s.count())
	}
	d := s.snapshot()[0]
	if d.Model != "appliance" || d.Container != "" ||
		d.Quant != "q4_0" || d.Context != 8192 || d.Engine != "llama.cpp" {
		t.Fatalf("draft lost its fields: %+v", d)
	}
	if len(d.Files) != 0 {
		t.Fatalf("a declared draft carries %d files, want 0", len(d.Files))
	}
	if err := protocol.ValidateModelPropose(d); err != nil {
		t.Fatalf("draft is not wire-clean: %v", err)
	}
}

func TestDeclaredLaneSkipsWithoutFacts(t *testing.T) {
	l := Lane{ID: "appliance", Context: 8192} // no quant
	s := &sent{}
	p := newProposer(t, []Lane{l}, map[string]protocol.ModelEntry{}, s)
	p.scan()
	if s.count() != 0 {
		t.Fatal("a declared lane without quant proposed")
	}
}

func TestNoResendOfDeclaredLane(t *testing.T) {
	l := Lane{ID: "appliance", Quant: "q4_0", Context: 8192}
	s := &sent{}
	p := newProposer(t, []Lane{l}, map[string]protocol.ModelEntry{}, s)
	p.scan()
	p.scan()
	if s.count() != 1 {
		t.Fatalf("the same declared facts were sent %d times, want 1",
			s.count())
	}
}

func TestSkips(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "m.gguf", "weights")
	cases := map[string]struct {
		lane      Lane
		cataloged bool
	}{
		"already cataloged": {lane("m", "gguf", dir), true},
		"no container": {Lane{
			ID: "m", Path: dir, Quant: "q4", Context: 8192,
		}, false},
		"no path": {Lane{
			ID: "m", Container: "gguf", Quant: "q4", Context: 8192,
		}, false},
		"no quant": {Lane{
			ID: "m", Container: "gguf", Path: dir, Context: 8192,
		}, false},
		"no context": {Lane{
			ID: "m", Container: "gguf", Path: dir, Quant: "q4",
		}, false},
	}
	for name, tc := range cases {
		s := &sent{}
		cat := map[string]protocol.ModelEntry{}
		if tc.cataloged {
			cat["m"] = protocol.ModelEntry{
				ID: "m", Quant: "q4_k_m", Context: 32768,
			}
		}
		p := newProposer(t, []Lane{tc.lane}, cat, s)
		p.scan()
		if s.count() != 0 {
			t.Errorf("%s: a proposal went out", name)
		}
	}
}

func TestGGUFAmbiguityRefuses(t *testing.T) {
	empty := t.TempDir()
	s := &sent{}
	p := newProposer(t, []Lane{lane("m", "gguf", empty)},
		map[string]protocol.ModelEntry{}, s)
	p.scan()
	if s.count() != 0 {
		t.Fatal("an empty directory proposed")
	}

	two := t.TempDir()
	writeFile(t, two, "a.gguf", "one")
	writeFile(t, two, "b.gguf", "two")
	s = &sent{}
	p = newProposer(t, []Lane{lane("m", "gguf", two)},
		map[string]protocol.ModelEntry{}, s)
	p.scan()
	if s.count() != 0 {
		t.Fatal("two containers proposed as one")
	}
}

func TestNamedFileResolvesAmbiguity(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "old-model.rad", "old-weights")
	writeFile(t, dir, "new-model.rad", "new-weights")
	l := lane("m", "rad", dir)
	l.File = "new-model.rad"
	s := &sent{}
	p := newProposer(t, []Lane{l},
		map[string]protocol.ModelEntry{}, s)
	p.scan()
	if s.count() != 1 {
		t.Fatalf("sent %d proposals, want 1", s.count())
	}
	if len(s.snapshot()[0].Files) != 1 ||
		s.snapshot()[0].Files[0].Name != "new-model.rad" {
		t.Fatalf("draft measured the wrong file: %+v",
			s.snapshot()[0].Files)
	}
}

func TestNamedFileMustBeACandidate(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "a.rad", "one")
	writeFile(t, dir, "b.rad", "two")
	for _, file := range []string{"missing.rad", "a.gguf", "sub/a.rad"} {
		if _, err := ContainerFilesNamed("rad", dir, file); err == nil {
			t.Errorf("--file %q accepted, want a refusal", file)
		}
	}
	if _, err := ContainerFilesNamed("rad", dir, "b.rad"); err != nil {
		t.Errorf("--file b.rad refused: %v", err)
	}
}

func TestNamedFileRefusesIndexSet(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "model.safetensors.index.json",
		`{"weight_map": {"blk.0": "model-00001-of-00001.safetensors"}}`)
	writeFile(t, dir, "model-00001-of-00001.safetensors", "shard")
	if _, err := ContainerFilesNamed(
		"safetensors", dir, "model-00001-of-00001.safetensors",
	); err == nil {
		t.Fatal("--file accepted on an index set; the index governs")
	}
	if _, err := ContainerFiles("safetensors", dir); err != nil {
		t.Fatalf("index set without --file refused: %v", err)
	}
}

func TestSafetensorsSet(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "model.safetensors.index.json",
		`{"weight_map": {
			"blk.0.attn": "model-00001-of-00002.safetensors",
			"blk.1.attn": "model-00002-of-00002.safetensors",
			"blk.2.attn": "model-00001-of-00002.safetensors"
		}}`)
	writeFile(t, dir, "model-00001-of-00002.safetensors", "shard-one")
	writeFile(t, dir, "model-00002-of-00002.safetensors", "shard-two")
	writeFile(t, dir, "README.md", "not weights")

	s := &sent{}
	p := newProposer(t, []Lane{lane("m", "safetensors", dir)},
		map[string]protocol.ModelEntry{}, s)
	p.scan()
	if s.count() != 1 {
		t.Fatalf("sent %d proposals, want 1", s.count())
	}
	files := s.snapshot()[0].Files
	if len(files) != 3 {
		t.Fatalf("set carries %d files, want 3", len(files))
	}
	if files[0].Name != "model.safetensors.index.json" {
		t.Fatalf("the index is not first: %+v", files)
	}
	if files[1].Name >= files[2].Name {
		t.Fatalf("shards are not in stable order: %+v", files)
	}

	broken := t.TempDir()
	writeFile(t, broken, "model.safetensors.index.json",
		`{"weight_map": {"blk.0": "missing.safetensors"}}`)
	s = &sent{}
	p = newProposer(t, []Lane{lane("m", "safetensors", broken)},
		map[string]protocol.ModelEntry{}, s)
	p.scan()
	if s.count() != 0 {
		t.Fatal("an incomplete set proposed")
	}

	bare := t.TempDir()
	writeFile(t, bare, "model.safetensors", "whole-model")
	s = &sent{}
	p = newProposer(t, []Lane{lane("m", "safetensors", bare)},
		map[string]protocol.ModelEntry{}, s)
	p.scan()
	if s.count() != 1 || len(s.snapshot()[0].Files) != 1 {
		t.Fatalf("bare safetensors did not propose as one file: %+v",
			s.snapshot())
	}
}

func TestQuantFormatSets(t *testing.T) {

	exl2 := t.TempDir()
	writeFile(t, exl2, "model.safetensors.index.json",
		`{"weight_map": {"blk.0": "output.safetensors"}}`)
	writeFile(t, exl2, "output.safetensors", "exl2-weights")
	s := &sent{}
	p := newProposer(t, []Lane{lane("m", "exl2", exl2)},
		map[string]protocol.ModelEntry{}, s)
	p.scan()
	if s.count() != 1 || len(s.snapshot()[0].Files) != 2 ||
		s.snapshot()[0].Files[0].Name != "model.safetensors.index.json" {
		t.Fatalf("the exl2 set is not index-first: %+v", s.snapshot())
	}

	exl3 := t.TempDir()
	writeFile(t, exl3, "quantization_config.json", "{\"quant_method\":\"exl3\"}")
	writeFile(t, exl3, "model.safetensors.index.json",
		`{"weight_map": {
			"blk.0": "model-00001-of-00002.safetensors",
			"blk.1": "model-00002-of-00002.safetensors"
		}}`)
	writeFile(t, exl3, "model-00001-of-00002.safetensors", "shard-one")
	writeFile(t, exl3, "model-00002-of-00002.safetensors", "shard-two")
	s = &sent{}
	p = newProposer(t, []Lane{lane("m", "exl3", exl3)},
		map[string]protocol.ModelEntry{}, s)
	p.scan()
	if s.count() != 1 || len(s.snapshot()[0].Files) != 4 ||
		s.snapshot()[0].Files[0].Name != "quantization_config.json" {
		t.Fatalf("the exl3 set does not lead with its quant config: "+
			"%+v", s.snapshot())
	}

	nvfp4 := t.TempDir()
	writeFile(t, nvfp4, "hf_quant_config.json", "{\"quantization\":\"nvfp4\"}")
	writeFile(t, nvfp4, "model.safetensors.index.json",
		`{"weight_map": {"blk.0": "model-00001-of-00001.safetensors"}}`)
	writeFile(t, nvfp4, "model-00001-of-00001.safetensors", "nvfp4-weights")
	s = &sent{}
	p = newProposer(t, []Lane{lane("m", "nvfp4", nvfp4)},
		map[string]protocol.ModelEntry{}, s)
	p.scan()
	if s.count() != 1 || len(s.snapshot()[0].Files) != 3 ||
		s.snapshot()[0].Files[0].Name != "hf_quant_config.json" {
		t.Fatalf("the nvfp4 set does not lead with its quant config: "+
			"%+v", s.snapshot())
	}

	for _, container := range []string{"exl3", "nvfp4"} {
		plain := t.TempDir()
		writeFile(t, plain, "model.safetensors", "plain-weights")
		s = &sent{}
		p = newProposer(t, []Lane{lane("m", container, plain)},
			map[string]protocol.ModelEntry{}, s)
		p.scan()
		if s.count() != 0 {
			t.Fatalf("a marker-less directory proposed as %s", container)
		}
	}
}

func TestNoResendOfSameBytes(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "m.gguf", "weights-v1")
	s := &sent{}
	p := newProposer(t, []Lane{lane("m", "gguf", dir)},
		map[string]protocol.ModelEntry{}, s)
	p.scan()
	p.scan()
	if s.count() != 1 {
		t.Fatalf("the same bytes were sent %d times, want 1", s.count())
	}

	writeFile(t, dir, "m.gguf", "weights-v2")
	p.scan()
	if s.count() != 2 {
		t.Fatalf("changed bytes were not re-proposed (%d sends)",
			s.count())
	}
}

func TestFailedSendNotRemembered(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "m.gguf", "weights")
	s := &sent{fail: fmt.Errorf("no live guildhall session")}
	p := newProposer(t, []Lane{lane("m", "gguf", dir)},
		map[string]protocol.ModelEntry{}, s)
	p.scan()
	if s.count() != 0 {
		t.Fatal("a failed send was counted as sent")
	}

	s.setFail(nil)
	p.send = sender(s)
	p.scan()
	if s.count() != 1 {
		t.Fatal("the unsent draft was not retried on the next catalog")
	}
}

func TestCollapseGuard(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "m.gguf", "weights")

	base := lane("m", "gguf", dir)
	cases := map[string]struct {
		entry     protocol.ModelEntry
		lane      Lane
		wantWarn  bool
		wantFacts []string
	}{
		"context collapse": {
			entry: protocol.ModelEntry{
				ID: "m", Quant: "q4_k_m", Context: 131072,
			},
			lane:     base,
			wantWarn: true,
			wantFacts: []string{
				"cataloged_context=131072", "lane_context=32768",
			},
		},
		"quant collapse": {
			entry: protocol.ModelEntry{
				ID: "m", Quant: "q8_0", Context: 32768,
			},
			lane:     base,
			wantWarn: true,
			wantFacts: []string{
				"cataloged_quant=q8_0", "lane_quant=q4_k_m",
			},
		},
		"case-only quant": {
			entry: protocol.ModelEntry{
				ID: "m", Quant: "Q4_K_M", Context: 32768,
			},
			lane:     base,
			wantWarn: false,
		},
		"true duplicate": {
			entry: protocol.ModelEntry{
				ID: "m", Quant: "q4_k_m", Context: 32768,
			},
			lane:     base,
			wantWarn: false,
		},
		"no-facts lane": {
			entry: protocol.ModelEntry{
				ID: "m", Quant: "q4_k_m", Context: 32768,
			},
			lane:     Lane{ID: "m", Container: "gguf", Path: dir},
			wantWarn: false,
		},
	}
	for name, tc := range cases {
		var buf bytes.Buffer
		s := &sent{}
		p := New(Config{
			Lanes:  []Lane{tc.lane},
			Engine: "llama.cpp",
			Cataloged: func(model string) (protocol.ModelEntry, bool) {
				return tc.entry, true
			},
			Send: sender(s),
			Log:  slog.New(slog.NewTextHandler(&buf, nil)),
		})
		p.scan()
		if s.count() != 0 {
			t.Errorf("%s: a proposal went out for a cataloged id", name)
		}
		log := buf.String()
		warned := strings.Contains(log, "different serving config")
		if warned != tc.wantWarn {
			t.Errorf("%s: warned=%v, want %v (log: %q)",
				name, warned, tc.wantWarn, log)
			continue
		}
		for _, fact := range tc.wantFacts {
			if !strings.Contains(log, fact) {
				t.Errorf("%s: the log lacks %q (log: %q)",
					name, fact, log)
			}
		}
	}
}

// TestDeclaredLaneSkipsMalformedDraft pins the declared arm's wire
// check: a proposer with no engine family drafts a frame §11's
// bounded fields refuse, and nothing is sent.
func TestDeclaredLaneSkipsMalformedDraft(t *testing.T) {
	l := Lane{ID: "appliance", Quant: "q4_0", Context: 8192}
	s := &sent{}
	p := New(Config{
		Lanes: []Lane{l},
		Cataloged: func(string) (protocol.ModelEntry, bool) {
			return protocol.ModelEntry{}, false
		},
		Send: sender(s),
	})
	p.scan()
	if s.count() != 0 {
		t.Fatalf("a malformed draft sent %d proposals, want 0", s.count())
	}
}

// TestDeclaredLaneResendsAfterSendFailure pins the guard's
// honesty: a send that fails records nothing, so the next scan
// sends the same draft again — the declared digest guards only
// what the hall actually took.
func TestDeclaredLaneResendsAfterSendFailure(t *testing.T) {
	l := Lane{ID: "appliance", Quant: "q4_0", Context: 8192}
	s := &sent{}
	s.setFail(errors.New("hall unreachable"))
	p := newProposer(t, []Lane{l}, map[string]protocol.ModelEntry{}, s)
	p.scan()
	if s.count() != 0 {
		t.Fatalf("a failing hall took %d frames, want 0", s.count())
	}
	s.setFail(nil)
	p.scan()
	if s.count() != 1 {
		t.Fatalf("the draft did not resend after the failure: %d",
			s.count())
	}
}
