package propose

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/protocol"
)

// A lane whose container is not one the guild blesses: the scan
// logs and moves on.
func TestUnknownContainerRefused(t *testing.T) {
	dir := t.TempDir()
	s := &sent{}
	p := newProposer(t, []Lane{lane("m", "zip", dir)},
		map[string]protocol.ModelEntry{}, s)
	p.scan()
	if len(s.frames) != 0 {
		t.Fatalf("unknown container proposed: %+v", s.frames)
	}
}

// A zero-byte shard passes the measurement and dies at the
// validator: the draft is malformed, nothing is sent.
func TestZeroByteShardRefused(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "empty.gguf", "")
	s := &sent{}
	p := newProposer(t, []Lane{lane("m", "gguf", dir)},
		map[string]protocol.ModelEntry{}, s)
	p.scan()
	if len(s.frames) != 0 {
		t.Fatalf("zero-byte shard proposed: %+v", s.frames)
	}
}

// The lane's file vanishes between listing and stat: a broken
// symlink names a file the directory does not hold.
func TestBrokenSymlinkStatFails(t *testing.T) {
	dir := t.TempDir()
	if err := os.Symlink(filepath.Join(dir, "gone.gguf"),
		filepath.Join(dir, "a.gguf")); err != nil {
		t.Fatal(err)
	}
	s := &sent{}
	p := newProposer(t, []Lane{lane("m", "gguf", dir)},
		map[string]protocol.ModelEntry{}, s)
	p.scan()
	if len(s.frames) != 0 {
		t.Fatalf("broken symlink proposed: %+v", s.frames)
	}
}

// The hash fails: the container does not measure.
func TestHashFailureRefused(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "weights.gguf", "shard")
	s := &sent{}
	p := newProposer(t, []Lane{lane("m", "gguf", dir)},
		map[string]protocol.ModelEntry{}, s)
	p.hash = func(path string) (string, error) {
		return "", errors.New("disk gone")
	}
	p.scan()
	if len(s.frames) != 0 {
		t.Fatalf("failed hash proposed: %+v", s.frames)
	}
}

// A marker set whose safetensors half is ambiguous: the marker is
// found, the set refuses, and nothing proposes.
func TestMarkerSetAmbiguousRefused(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "quantization_config.json",
		`{"quant_method":"exl3"}`)
	writeFile(t, dir, "model-00001-of-00002.safetensors", "one")
	writeFile(t, dir, "model-00002-of-00002.safetensors", "two")
	s := &sent{}
	p := newProposer(t, []Lane{lane("m", "exl3", dir)},
		map[string]protocol.ModelEntry{}, s)
	p.scan()
	if len(s.frames) != 0 {
		t.Fatalf("ambiguous marker set proposed: %+v", s.frames)
	}
}

// The safetensors index's own faults: unreadable, unparseable, and
// empty.
func TestSafetensorsIndexFaults(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads through 0000 modes")
	}
	// The index cannot be read.
	dir := t.TempDir()
	writeFile(t, dir, "model.safetensors.index.json",
		`{"weight_map": {"blk.0": "a.safetensors"}}`)
	writeFile(t, dir, "a.safetensors", "shard")
	if err := os.Chmod(
		filepath.Join(dir, "model.safetensors.index.json"), 0000,
	); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(
			filepath.Join(dir, "model.safetensors.index.json"), 0644)
	})
	s := &sent{}
	p := newProposer(t, []Lane{lane("m", "safetensors", dir)},
		map[string]protocol.ModelEntry{}, s)
	p.scan()
	if len(s.frames) != 0 {
		t.Fatalf("unreadable index proposed: %+v", s.frames)
	}
	// The index is not JSON.
	dir = t.TempDir()
	writeFile(t, dir, "model.safetensors.index.json", "not json")
	s = &sent{}
	p = newProposer(t, []Lane{lane("m", "safetensors", dir)},
		map[string]protocol.ModelEntry{}, s)
	p.scan()
	if len(s.frames) != 0 {
		t.Fatalf("garbage index proposed: %+v", s.frames)
	}
	// The index names no shards.
	dir = t.TempDir()
	writeFile(t, dir, "model.safetensors.index.json",
		`{"weight_map": {}}`)
	s = &sent{}
	p = newProposer(t, []Lane{lane("m", "safetensors", dir)},
		map[string]protocol.ModelEntry{}, s)
	p.scan()
	if len(s.frames) != 0 {
		t.Fatalf("empty index proposed: %+v", s.frames)
	}
}

// A poke landing mid-scan is absorbed: the second CatalogChanged
// returns while the first scan still runs.
func TestCatalogChangedAbsorbsPoke(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "weights.gguf", "shard")
	block := make(chan struct{})
	s := &sent{fail: nil}
	p := New(Config{
		Lanes:  []Lane{lane("m", "gguf", dir)},
		Engine: "llama.cpp",
		Cataloged: func(model string) (protocol.ModelEntry, bool) {
			return protocol.ModelEntry{}, false
		},
		Send: sender(s),
		Hash: func(path string) (string, error) {
			<-block
			return "aabbccddeeff00112233445566778899" +
				"aabbccddeeff00112233445566778899", nil
		},
	})
	p.CatalogChanged()
	p.CatalogChanged() // absorbed: the scan is running
	close(block)
	// The scan is a goroutine; wait for the frame to land.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(s.frames) == 1 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("the scan never proposed: %+v", s.frames)
}
