package reliability

import "testing"

// A tracker with no store: load marks the tracker loaded and returns
// without a store read — the memory-only shape. The second call sees
// the loaded flag and returns at once.
func TestLoadNilStore(t *testing.T) {
	tr := New(Config{FlushEvery: -1})
	tr.load()
	tr.load()
	if !tr.loaded {
		t.Error("load did not mark the tracker loaded")
	}
}
