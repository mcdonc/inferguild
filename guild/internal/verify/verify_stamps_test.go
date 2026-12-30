package verify_test

// The stamp cache's persistence pins (#308): the stamps survive a
// restart and an unchanged container cache-hits, a changed file
// re-hashes and refuses, a refused pass keeps the banked stamps
// for the next restart, a substituted file still misses on the
// kernel identity, a stamp file that does not load is a miss and
// never a refusal, the hashing window names itself in the
// journal before the first byte is read, and a store the daemon
// closed banks nothing — a pass still in flight at close writes
// no stamps (#478).

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/guild/internal/verify"
	"github.com/mcdonc/inferguild/protocol"
)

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

	st, err := os.Stat(f.stampPath)
	if err != nil {
		t.Fatalf("the stamp file was never banked: %v", err)
	}
	if perm := st.Mode().Perm(); perm != 0o600 {
		t.Errorf("stamp file mode = %o, want 0600", perm)
	}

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

func TestStampsMissWhenTheFileChanged(t *testing.T) {
	f := newFixture(t)
	if err := f.accept(1, f.entries); err != nil {
		t.Fatal(err)
	}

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

	doc := readStamps(t, f.stampPath)
	if _, present := doc.Models["mock-8b-q4"]; !present {
		t.Fatal("the refused pass wiped the model's banked stamps")
	}
}

func TestRefusedPassKeepsTheBankedStamps(t *testing.T) {
	f := newFixture(t)
	if err := f.accept(1, f.entries); err != nil {
		t.Fatal(err)
	}
	if n := f.hashes.count(); n != 1 {
		t.Fatalf("the first pass hashed %d times, want 1", n)
	}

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

func TestUnreadableStampFileIsAMiss(t *testing.T) {
	f := newFixture(t)
	if err := f.accept(1, f.entries); err != nil {
		t.Fatal(err)
	}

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
		if got := attrAny(rec, "model"); got != "mock-8b-q4" {
			t.Errorf("hashing line model = %v, want mock-8b-q4", got)
		}
		if got := attrAny(rec, "path"); got != f.file {
			t.Errorf("hashing line path = %v, want %q", got, f.file)
		}
		if got := attrAny(rec, "bytes"); got != int64(len(weights)) {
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

func attrAny(rec slog.Record, key string) any {
	var got any
	rec.Attrs(func(a slog.Attr) bool {
		if a.Key == key {
			got = a.Value.Any()
			return false
		}
		return true
	})
	return got
}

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

// TestClosedStoreBanksNothing pins #478's daemon-side half: the
// daemon closes the store when its loops stop, and a pass still
// in flight at that moment finishes without banking its stamps —
// the stamp file never appears in a state dir the daemon has left
// — and the closed store refuses the next catalog.
func TestClosedStoreBanksNothing(t *testing.T) {
	f := newFixture(t)

	// A hash that holds the worker's pass mid-flight until the
	// test releases it: Close lands while the pass runs.
	blocked := &blockHash{
		release: make(chan struct{}),
		entered: make(chan struct{}, 1),
	}
	store, err := verify.New(verify.Config{
		KeyPath:   f.keyPath,
		Models:    f.models(),
		StampPath: f.stampPath,
		Hash:      blocked.hash,
		Log:       discardLogger(),
	})
	if err != nil {
		t.Fatalf("verify.New: %v", err)
	}

	signed := f.mustSign(1, f.entries)
	if err := store.SetCatalog(
		signed.Version, signed.Catalog, signed.Signature,
	); err != nil {
		t.Fatalf("SetCatalog: %v", err)
	}
	<-blocked.entered
	store.Close()
	close(blocked.release)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if !store.WaitPass(ctx, 0) {
		t.Fatal("the blocked pass never landed")
	}
	if _, err := os.Stat(f.stampPath); !os.IsNotExist(err) {
		t.Fatalf("the closed store banked stamps: %v", err)
	}

	// The closed store refuses a well-signed catalog: the only
	// refusal left for a valid version-2 snapshot is the close.
	next := f.mustSign(2, f.entries)
	if err := store.SetCatalog(
		next.Version, next.Catalog, next.Signature,
	); err == nil {
		t.Fatal("the closed store accepted a catalog")
	}
	store.Close() // idempotent
}

// blockHash is a Hash that signals on its first call and then
// blocks every call until release: the worker's pass is held
// mid-flight while the test closes the store.
type blockHash struct {
	release chan struct{}
	entered chan struct{}
	once    sync.Once
}

func (b *blockHash) hash(path string) (string, error) {
	b.once.Do(func() { close(b.entered) })
	<-b.release
	return verifyHash(path)
}
