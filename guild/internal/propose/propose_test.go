package propose

// The proposal lane's measurement rules (#119): what gets drafted,
// what gets skipped, and what never sends twice.

import (
	"bytes"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mcdonc/inferguild/guild/internal/verify"
	"github.com/mcdonc/inferguild/protocol"
)

// lane is a container-shaped lane for the fixtures.
func lane(id, container, dir string) Lane {
	return Lane{
		ID:        id,
		Container: container,
		Path:      dir,
		Quant:     "q4_k_m",
		Context:   32768,
	}
}

// writeFile puts one file with known bytes into dir.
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

// sent collects the frames the fake sender saw. fail makes every
// send fail until cleared — the "hall offline" shape.
type sent struct {
	frames []*protocol.ModelPropose
	fail   error
}

// sender returns a fake Sender wired to s.
func sender(s *sent) Sender {
	return func(p *protocol.ModelPropose) error {
		if s.fail != nil {
			return s.fail
		}
		s.frames = append(s.frames, p)
		return nil
	}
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

// TestProposesMeasuredContainer pins the happy path: a gguf lane
// whose id the catalog lacks is drafted with the file's measured
// hash and size, and the claimed facts ride verbatim.
func TestProposesMeasuredContainer(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "qwen3-14b-q4.gguf", "weights-bytes")
	s := &sent{}
	p := newProposer(t, []Lane{lane("qwen3-14b-q4", "gguf", dir)},
		map[string]protocol.ModelEntry{}, s)
	p.scan()
	if len(s.frames) != 1 {
		t.Fatalf("sent %d proposals, want 1", len(s.frames))
	}
	d := s.frames[0]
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

// TestSkips pins the skip rules: cataloged ids are never proposed,
// lane-less models never are (no declared-only, weights-less
// proposals), and a lane without the claimed quant or context is
// skipped — not sent half-empty.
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
		if len(s.frames) != 0 {
			t.Errorf("%s: a proposal went out", name)
		}
	}
}

// TestGGUFAmbiguityRefuses pins the one-container rule at
// measurement: zero or two gguf files name no single artifact, and
// the lane sends nothing rather than making the founder guess.
func TestGGUFAmbiguityRefuses(t *testing.T) {
	empty := t.TempDir()
	s := &sent{}
	p := newProposer(t, []Lane{lane("m", "gguf", empty)},
		map[string]protocol.ModelEntry{}, s)
	p.scan()
	if len(s.frames) != 0 {
		t.Fatal("an empty directory proposed")
	}

	two := t.TempDir()
	writeFile(t, two, "a.gguf", "one")
	writeFile(t, two, "b.gguf", "two")
	s = &sent{}
	p = newProposer(t, []Lane{lane("m", "gguf", two)},
		map[string]protocol.ModelEntry{}, s)
	p.scan()
	if len(s.frames) != 0 {
		t.Fatal("two containers proposed as one")
	}
}

// TestSafetensorsSet pins the index-plus-shards enumeration: the
// index first, the distinct shards it names after, a missing shard
// refusing the whole set, and a bare model.safetensors standing as
// its own set.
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
	if len(s.frames) != 1 {
		t.Fatalf("sent %d proposals, want 1", len(s.frames))
	}
	files := s.frames[0].Files
	if len(files) != 3 {
		t.Fatalf("set carries %d files, want 3", len(files))
	}
	if files[0].Name != "model.safetensors.index.json" {
		t.Fatalf("the index is not first: %+v", files)
	}
	if files[1].Name >= files[2].Name {
		t.Fatalf("shards are not in stable order: %+v", files)
	}

	// A shard the index names but the directory lacks refuses the
	// set — a proposal is measured whole.
	broken := t.TempDir()
	writeFile(t, broken, "model.safetensors.index.json",
		`{"weight_map": {"blk.0": "missing.safetensors"}}`)
	s = &sent{}
	p = newProposer(t, []Lane{lane("m", "safetensors", broken)},
		map[string]protocol.ModelEntry{}, s)
	p.scan()
	if len(s.frames) != 0 {
		t.Fatal("an incomplete set proposed")
	}

	// A bare model.safetensors is its own set.
	bare := t.TempDir()
	writeFile(t, bare, "model.safetensors", "whole-model")
	s = &sent{}
	p = newProposer(t, []Lane{lane("m", "safetensors", bare)},
		map[string]protocol.ModelEntry{}, s)
	p.scan()
	if len(s.frames) != 1 || len(s.frames[0].Files) != 1 {
		t.Fatalf("bare safetensors did not propose as one file: %+v",
			s.frames)
	}
}

// TestQuantFormatSets pins the snapshot lanes' measurement (#143):
// an exl2 set is the index plus its shards (or one bare shard); an
// exl3 or nvfp4 set leads with its quant config marker, and a
// declaration over a directory without the marker refuses — that
// directory is a safetensors set.
func TestQuantFormatSets(t *testing.T) {
	// An exl2 quant dir: the index plus its output.safetensors.
	exl2 := t.TempDir()
	writeFile(t, exl2, "model.safetensors.index.json",
		`{"weight_map": {"blk.0": "output.safetensors"}}`)
	writeFile(t, exl2, "output.safetensors", "exl2-weights")
	s := &sent{}
	p := newProposer(t, []Lane{lane("m", "exl2", exl2)},
		map[string]protocol.ModelEntry{}, s)
	p.scan()
	if len(s.frames) != 1 || len(s.frames[0].Files) != 2 ||
		s.frames[0].Files[0].Name != "model.safetensors.index.json" {
		t.Fatalf("the exl2 set is not index-first: %+v", s.frames)
	}

	// An exl3 quant dir: the quant config leads, then the set.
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
	if len(s.frames) != 1 || len(s.frames[0].Files) != 4 ||
		s.frames[0].Files[0].Name != "quantization_config.json" {
		t.Fatalf("the exl3 set does not lead with its quant config: %+v", s.frames)
	}

	// An nvfp4 checkpoint: the quant config leads, then the set.
	nvfp4 := t.TempDir()
	writeFile(t, nvfp4, "hf_quant_config.json", "{\"quantization\":\"nvfp4\"}")
	writeFile(t, nvfp4, "model.safetensors.index.json",
		`{"weight_map": {"blk.0": "model-00001-of-00001.safetensors"}}`)
	writeFile(t, nvfp4, "model-00001-of-00001.safetensors", "nvfp4-weights")
	s = &sent{}
	p = newProposer(t, []Lane{lane("m", "nvfp4", nvfp4)},
		map[string]protocol.ModelEntry{}, s)
	p.scan()
	if len(s.frames) != 1 || len(s.frames[0].Files) != 3 ||
		s.frames[0].Files[0].Name != "hf_quant_config.json" {
		t.Fatalf("the nvfp4 set does not lead with its quant config: %+v", s.frames)
	}

	// A directory without the marker is a safetensors set — a quant
	// declaration over it refuses rather than mislabels the bytes.
	for _, container := range []string{"exl3", "nvfp4"} {
		plain := t.TempDir()
		writeFile(t, plain, "model.safetensors", "plain-weights")
		s = &sent{}
		p = newProposer(t, []Lane{lane("m", container, plain)},
			map[string]protocol.ModelEntry{}, s)
		p.scan()
		if len(s.frames) != 0 {
			t.Fatalf("a marker-less directory proposed as %s", container)
		}
	}
}

// TestNoResendOfSameBytes pins the digest guard: the second
// catalog update re-proposes nothing for a draft already sent, but
// changed bytes (a corrected path, a re-quant) go out again. One
// proposer, two scans — the guard is the proposer's memory.
func TestNoResendOfSameBytes(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "m.gguf", "weights-v1")
	s := &sent{}
	p := newProposer(t, []Lane{lane("m", "gguf", dir)},
		map[string]protocol.ModelEntry{}, s)
	p.scan()
	p.scan()
	if len(s.frames) != 1 {
		t.Fatalf("the same bytes were sent %d times, want 1", len(s.frames))
	}

	writeFile(t, dir, "m.gguf", "weights-v2")
	p.scan()
	if len(s.frames) != 2 {
		t.Fatalf("changed bytes were not re-proposed (%d sends)",
			len(s.frames))
	}
}

// TestFailedSendNotRemembered pins the guard's honest edge: a send
// that fails (the hall offline) is not remembered, so the next
// catalog update retries the draft.
func TestFailedSendNotRemembered(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "m.gguf", "weights")
	s := &sent{fail: fmt.Errorf("no live guildhall session")}
	p := newProposer(t, []Lane{lane("m", "gguf", dir)},
		map[string]protocol.ModelEntry{}, s)
	p.scan()
	if len(s.frames) != 0 {
		t.Fatal("a failed send was counted as sent")
	}

	s.fail = nil
	p.send = sender(s)
	p.scan()
	if len(s.frames) != 1 {
		t.Fatal("the unsent draft was not retried on the next catalog")
	}
}

// TestCollapseGuard pins #206's member-side guard: a lane whose id
// the catalog already carries at a different serving config is not
// proposed, and the journal says so with both sets of facts. The
// comparison is per stated word, the way checkWords and judgeWords
// compare (#147): quant folds case, context is exact. The same id
// at the same facts is a true duplicate and skips quietly — the
// guard must not cry wolf on the normal case.
func TestCollapseGuard(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "m.gguf", "weights")

	base := lane("m", "gguf", dir) // q4_k_m at 32768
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
		if len(s.frames) != 0 {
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
