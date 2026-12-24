package verify_test

// The stamp cache's persistence pins (#308): the stamps survive a
// restart and an unchanged container cache-hits, a changed file
// re-hashes and refuses, a refused pass keeps the banked stamps
// for the next restart, a substituted file still misses on the
// kernel identity, a stamp file that does not load is a miss and
// never a refusal, and the hashing window names itself in the
// journal before the first byte is read.

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/mcdonc/inferguild/protocol"
)

// TestStampsSurviveARestart pins the acceptance criterion's first
// half: the first lifetime banks its stamps, the second lifetime's
// first pass cache-hits them, and the model verifies in milliseconds
// without a single byte re-read.
func TestStampsSurviveARestart(t *testing.T) {
	f := newFixture(t)
	if err := f.accept(1, f.entries); err != nil {
		t.Fatal(err)
	}
	if n := f.hashes.count(); n != 1 {
		t.Fatalf("the first pass hashed %d times, want 1", n)
	}
	digest, assurance, ok := f.store.Verified("mock-8b-q4")
	if !ok || assurance != protocol.AssuranceHashVerified {
		t.Fatalf(
			"the first pass did not verify hash-verified "+
				"(ok=%v assurance=%q)",
			ok, assurance,
		)
	}

	// The cache is banked beside the pinned key, 0600 like the
	// credential files: the stamps attest bytes, and a
	// world-writable attestation cache is a forgery surface.
	st, err := os.Stat(f.stampPath)
	if err != nil {
		t.Fatalf("the stamp file was never banked: %v", err)
	}
	if perm := st.Mode().Perm(); perm != 0o600 {
		t.Errorf("stamp file mode = %o, want 0600", perm)
	}

	// The restart: a new store over the same world — same weights
	// file, same key, same stamp file.
	store2 := f.reborn(nil)
	if err := f.acceptOn(store2, 2, f.entries); err != nil {
		t.Fatal(err)
	}
	if n := f.hashes.count(); n != 1 {
		t.Fatalf("the restart re-hashed: %d hashes, want the cache to hold", n)
	}
	d2, a2, ok2 := store2.Verified("mock-8b-q4")
	if !ok2 || a2 != protocol.AssuranceHashVerified || d2 != digest {
		t.Fatalf(
			"the restarted store did not verify the same way "+
				"(ok=%v assurance=%q digest=%q, want %q)",
			ok2, a2, d2, digest,
		)
	}

	// The banked stamps name the file and the manifest hash they
	// verified — the cache's claim, readable by an operator.
	doc := readStamps(t, f.stampPath)
	m, present := doc.Models["mock-8b-q4"]
	if !present {
		t.Fatal("the verified model is absent from the stamp file")
	}
	if m.Digest != digest {
		t.Errorf("banked digest = %q, want %q", m.Digest, digest)
	}
	if len(m.Stamps) != 1 {
		t.Fatalf("banked stamps = %d, want 1", len(m.Stamps))
	}
	if m.Stamps[0].Path != f.file || m.Stamps[0].Want != f.sha {
		t.Errorf(
			"banked stamp = %q/%q, want %q/%q",
			m.Stamps[0].Path, m.Stamps[0].Want, f.file, f.sha,
		)
	}
}

// TestStampsMissWhenTheFileChanged pins the miss half: bytes that
// no longer match the manifest re-hash and refuse, and the refused
// model's stamps do not outlive the pass.
func TestStampsMissWhenTheFileChanged(t *testing.T) {
	f := newFixture(t)
	if err := f.accept(1, f.entries); err != nil {
		t.Fatal(err)
	}
	// The member swaps the weights: same name, different bytes.
	if err := os.WriteFile(
		f.file, []byte("different weights, same name"), 0o644,
	); err != nil {
		t.Fatal(err)
	}

	store2 := f.reborn(nil)
	if err := f.acceptOn(store2, 2, f.entries); err != nil {
		t.Fatal(err)
	}
	if n := f.hashes.count(); n != 2 {
		t.Fatalf("a changed file did not re-hash: %d hashes, want 2", n)
	}
	if _, _, ok := store2.Verified("mock-8b-q4"); ok {
		t.Fatal("mismatched bytes verified off a stale stamp")
	}
	// The refused model's banked stamps survive the pass: a
	// refusal is often transient, and a kept stamp can never
	// falsely hit — the hit requires the file's current identity
	// and the current manifest's hash (see
	// TestRefusedPassKeepsTheBankedStamps).
	doc := readStamps(t, f.stampPath)
	if _, present := doc.Models["mock-8b-q4"]; !present {
		t.Fatal("the refused pass wiped the model's banked stamps")
	}
}

// TestRefusedPassKeepsTheBankedStamps pins the merge half of
// persistence: a pass that refuses a model — the catalog entry
// wobbled, a stat failed — does not wipe the model's banked
// stamps, so a restart after the wobble still cache-hits instead
// of re-hashing. The kept stamp can never falsely hit: the hit
// requires the file's current kernel identity and the current
// manifest's hash, so the entry only fires while the claim is
// still true. The wobble here is in the catalog — the weights file
// is never touched, the shape every transient refusal shares.
func TestRefusedPassKeepsTheBankedStamps(t *testing.T) {
	f := newFixture(t)
	if err := f.accept(1, f.entries); err != nil {
		t.Fatal(err)
	}
	if n := f.hashes.count(); n != 1 {
		t.Fatalf("the first pass hashed %d times, want 1", n)
	}

	// A catalog that names different bytes for the file: the pass
	// refuses the model, the bytes hashing to something else. Only
	// the artifact set matters — that is what the hash lane reads.
	wobbled := deepCopyEntries(f.entries)
	wobbled[0].Artifacts[0].Files[0].SHA256 = flipHexByte(
		wobbled[0].Artifacts[0].Files[0].SHA256,
	)
	if err := f.accept(2, wobbled); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := f.store.Verified("mock-8b-q4"); ok {
		t.Fatal("the wobbled catalog verified the model")
	}
	doc := readStamps(t, f.stampPath)
	if _, present := doc.Models["mock-8b-q4"]; !present {
		t.Fatal("the refused pass wiped the model's banked stamps")
	}

	// The catalog is corrected; a restart over the untouched file
	// cache-hits the banked stamps instead of re-hashing. The
	// refusal pass's one re-hash is the only hash in the count.
	store2 := f.reborn(nil)
	if err := f.acceptOn(store2, 3, f.entries); err != nil {
		t.Fatal(err)
	}
	if n := f.hashes.count(); n != 2 {
		t.Fatalf(
			"the restart re-hashed: %d hashes, want 2 — "+
				"the banked stamp should have cache-hit",
			n,
		)
	}
	if _, assurance, ok := store2.Verified("mock-8b-q4"); !ok ||
		assurance != protocol.AssuranceHashVerified {
		t.Fatal("the corrected catalog did not verify off the banked stamps")
	}
}

// TestStampsMissWhenTheFileWasSubstituted pins the forgery defense
// across the restart: identical bytes in a different file — new
// inode, mtime restored — still miss, because the persisted stamp
// carries the kernel identity the substitution moved.
func TestStampsMissWhenTheFileWasSubstituted(t *testing.T) {
	f := newFixture(t)
	if err := f.accept(1, f.entries); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(f.file)
	if err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(f.dir, "substitute.gguf")
	if err := os.WriteFile(sub, weights, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(sub, st.ModTime(), st.ModTime()); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(sub, f.file); err != nil {
		t.Fatal(err)
	}

	store2 := f.reborn(nil)
	if err := f.acceptOn(store2, 2, f.entries); err != nil {
		t.Fatal(err)
	}
	if n := f.hashes.count(); n != 2 {
		t.Fatalf(
			"a substituted file cache-hit across the restart: "+
				"%d hashes, want 2 — the persisted stamp missed the inode",
			n,
		)
	}
	if _, _, ok := store2.Verified("mock-8b-q4"); !ok {
		t.Fatal("identical bytes should still verify")
	}
}

// TestUnreadableStampFileIsAMiss pins the fail-open shape of the
// cache: broken bytes or a future version are a miss and a re-hash,
// never a refusal — the stamps are a cache, not a contract.
func TestUnreadableStampFileIsAMiss(t *testing.T) {
	f := newFixture(t)
	if err := f.accept(1, f.entries); err != nil {
		t.Fatal(err)
	}

	// Broken bytes.
	if err := os.WriteFile(f.stampPath, []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	store2 := f.reborn(nil)
	if err := f.acceptOn(store2, 2, f.entries); err != nil {
		t.Fatal(err)
	}
	if n := f.hashes.count(); n != 2 {
		t.Fatalf("a broken stamp file did not miss: %d hashes, want 2", n)
	}
	if _, _, ok := store2.Verified("mock-8b-q4"); !ok {
		t.Fatal("a broken stamp file refused the model")
	}

	// A future version: ignored, not migrated.
	if err := os.WriteFile(
		f.stampPath, []byte(`{"version":999,"models":{}}`), 0o644,
	); err != nil {
		t.Fatal(err)
	}
	store3 := f.reborn(nil)
	if err := f.acceptOn(store3, 3, f.entries); err != nil {
		t.Fatal(err)
	}
	if n := f.hashes.count(); n != 3 {
		t.Fatalf("a future-version stamp file did not miss: %d hashes, want 3", n)
	}
	if _, _, ok := store3.Verified("mock-8b-q4"); !ok {
		t.Fatal("a future-version stamp file refused the model")
	}
}

// TestHashingWindowNamesItselfInTheJournal pins the second
// acceptance criterion: the pass that hashes logs the work before
// the first byte — model, path, size — so the silent window between
// "guildhall connected" and the model becoming routable is visible.
// The cache-hit pass logs nothing: the window only exists when the
// hash does.
func TestHashingWindowNamesItselfInTheJournal(t *testing.T) {
	rl := &recordLogger{}
	f := newFixtureWithLog(t, slog.New(rl))
	if err := f.accept(1, f.entries); err != nil {
		t.Fatal(err)
	}

	found := false
	for _, rec := range rl.records() {
		if !strings.Contains(rec.Message, "hashing in place") {
			continue
		}
		found = true
		if got, _ := attrAny(rec, "model"); got != "mock-8b-q4" {
			t.Errorf("hashing line model = %v, want mock-8b-q4", got)
		}
		if got, _ := attrAny(rec, "path"); got != f.file {
			t.Errorf("hashing line path = %v, want %q", got, f.file)
		}
		if got, _ := attrAny(rec, "bytes"); got != int64(len(weights)) {
			t.Errorf("hashing line bytes = %v, want %d", got, len(weights))
		}
	}
	if !found {
		t.Fatal("the hashing window never named itself in the journal")
	}

	// The restart's cache-hit pass announces no hash — and does
	// report loading the cache.
	rl2 := &recordLogger{}
	store2 := f.reborn(slog.New(rl2))
	if err := f.acceptOn(store2, 2, f.entries); err != nil {
		t.Fatal(err)
	}
	loaded := false
	for _, rec := range rl2.records() {
		if strings.Contains(rec.Message, "hashing in place") {
			t.Fatal("the cache-hit pass still announced a hash")
		}
		if strings.Contains(rec.Message, "stamp cache loaded") {
			loaded = true
		}
	}
	if !loaded {
		t.Fatal("the restart never reported loading the stamp cache")
	}
}

// recordLogger is a slog.Handler that keeps every record for
// assertion.
type recordLogger struct {
	mu   sync.Mutex
	recs []slog.Record
}

func (r *recordLogger) Enabled(context.Context, slog.Level) bool { return true }

func (r *recordLogger) Handle(_ context.Context, rec slog.Record) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.recs = append(r.recs, rec.Clone())
	return nil
}

func (r *recordLogger) WithAttrs([]slog.Attr) slog.Handler { return r }
func (r *recordLogger) WithGroup(string) slog.Handler      { return r }

func (r *recordLogger) records() []slog.Record {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]slog.Record(nil), r.recs...)
}

// attrAny reads one attribute off a captured record.
func attrAny(rec slog.Record, key string) (any, bool) {
	var (
		got any
		ok  bool
	)
	rec.Attrs(func(a slog.Attr) bool {
		if a.Key == key {
			got, ok = a.Value.Any(), true
			return false
		}
		return true
	})
	return got, ok
}

// persistedStamps mirrors the on-disk stamp cache's shape — the
// wire form, read the way an operator (or a future migration) would.
type persistedStamps struct {
	Version int `json:"version"`
	Models  map[string]struct {
		Digest    string `json:"digest"`
		Assurance string `json:"assurance"`
		Stamps    []struct {
			Path  string `json:"path"`
			Ino   uint64 `json:"ino"`
			Ctime int64  `json:"ctime"`
			Size  int64  `json:"size"`
			Mtime int64  `json:"mtime"`
			Want  string `json:"want"`
		} `json:"stamps"`
	} `json:"models"`
}

func readStamps(t *testing.T, path string) persistedStamps {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read the stamp file: %v", err)
	}
	var doc persistedStamps
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatalf("the stamp file is not valid JSON: %v", err)
	}
	return doc
}
