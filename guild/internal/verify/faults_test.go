package verify_test

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/guild/internal/verify"
	"github.com/mcdonc/inferguild/internal/catalog"
	"github.com/mcdonc/inferguild/internal/testutil"
	"github.com/mcdonc/inferguild/protocol"
)

func TestNewFaults(t *testing.T) {
	// No key pinned.
	if _, err := verify.New(verify.Config{}); err == nil ||
		!strings.Contains(err.Error(), "no guild key") {
		t.Fatalf("no key: %v", err)
	}
	// The key file is not a key.
	dir := t.TempDir()
	bad := filepath.Join(dir, "guild.pub")
	if err := os.WriteFile(bad, []byte("not a pem"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := verify.New(verify.Config{KeyPath: bad}); err == nil {
		t.Fatal("garbage key passed")
	}
	// A nil log is replaced, not dereferenced.
	f := newFixture(t)
	store, err := verify.New(verify.Config{
		KeyPath: f.keyPath,
		Models:  f.models(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := store.PublicKey(); got == nil {
		t.Fatal("no public key")
	}
}

// The per-model verification faults: one bad shape per accept.
func TestVerificationFaults(t *testing.T) {
	// A failed model verification does not fail the catalog: the
	// model simply ends unverified, and the log names why.
	buf := &safeBuffer{}
	f2 := newFixtureWithLog(t, slog.New(slog.NewTextHandler(buf, nil)))
	entry := f2.entries[0]
	// No artifact set of the located container.
	rad := entry
	rad.Artifacts = []protocol.ArtifactSet{{
		Format: "rad",
		Files:  entry.Artifacts[0].Files,
	}}
	if err := f2.accept(2, []protocol.ModelEntry{rad}); err != nil {
		t.Fatalf("wrong container set: %v", err)
	}
	if _, _, ok := f2.store.Verified("mock-8b-q4"); ok {
		t.Fatal("wrong container set verified")
	}
	if !strings.Contains(buf.String(), "no gguf artifact set") {
		t.Fatalf("log: %s", buf.String())
	}
	// The loc's own faults: no base, a missing base, a file base,
	// and a set file that is not on disk.
	for _, tc := range []struct {
		base string
		want string
	}{
		{"", "no weights directory"},
		{filepath.Join(t.TempDir(), "gone"), "weights directory"},
		{f2.file, "not a directory"},
		{t.TempDir(), "on disk"},
	} {
		locs := []verify.ModelLoc{{
			ID: "mock-8b-q4", Base: tc.base, Container: "gguf",
		}}
		store, err := verify.New(verify.Config{
			KeyPath: f2.keyPath, Models: locs,
			Log: discardLogger(),
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := f2.acceptOn(store, 1, f2.entries); err != nil {
			t.Fatalf("base %q: %v", tc.base, err)
		}
		if _, _, ok := store.Verified("mock-8b-q4"); ok {
			t.Fatalf("base %q verified", tc.base)
		}
	}
}

// hashUnchanged's mid-hash faults: the hash failing, the file
// vanishing while hashed, and the file changing under the hash.
// A mid-hash fault lands as the model's refusal reason in the log,
// never as a catalog error.
func TestHashUnchangedFaults(t *testing.T) {
	// The hash fails.
	buf := &safeBuffer{}
	f := newFixtureWithLog(t, slog.New(slog.NewTextHandler(buf, nil)))
	f.hashes.inner = func(path string) (string, error) {
		return "", errors.New("disk gone")
	}
	if err := f.accept(2, f.entries); err != nil {
		t.Fatalf("hash error: %v", err)
	}
	if _, _, ok := f.store.Verified("mock-8b-q4"); ok {
		t.Fatal("failed hash verified")
	}
	if !strings.Contains(buf.String(), "disk gone") {
		t.Fatalf("log: %s", buf.String())
	}

	// The file is removed while hashing.
	f = newFixture(t)
	f.hashes.inner = func(path string) (string, error) {
		_ = os.Remove(path)
		return verifyHash(path)
	}
	if err := f.accept(2, f.entries); err != nil {
		t.Fatalf("vanishing file: %v", err)
	}
	if _, _, ok := f.store.Verified("mock-8b-q4"); ok {
		t.Fatal("vanishing file verified")
	}

	// The file changes while hashing.
	f = newFixture(t)
	f.hashes.inner = func(path string) (string, error) {
		_ = os.WriteFile(path, append(append(
			[]byte{}, weights...), 'x'), 0644)
		return verifyHash(path)
	}
	if err := f.accept(2, f.entries); err != nil {
		t.Fatalf("changing file: %v", err)
	}
	if _, _, ok := f.store.Verified("mock-8b-q4"); ok {
		t.Fatal("changing file verified")
	}
}

// The stamp cache cannot be persisted: a read-only directory.
func TestStampPersistFault(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes through 0500 modes")
	}
	f := newFixture(t)
	ro := t.TempDir()
	if err := os.Chmod(ro, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(ro, 0700) })
	store, err := verify.New(verify.Config{
		KeyPath:   f.keyPath,
		Models:    f.models(),
		Hash:      f.hashes.hash,
		StampPath: filepath.Join(ro, "stamps.json"),
		Log:       discardLogger(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.acceptOn(store, 1, f.entries); err != nil {
		t.Fatalf("accept: %v", err)
	}
}

// The verification queue's overflow refusal: a worker stalled on
// one hash while a flood of catalogs lands.
func TestQueueOverflowRefused(t *testing.T) {
	f := newFixture(t)
	block := make(chan struct{})
	var once sync.Once
	f.hashes.inner = func(path string) (string, error) {
		once.Do(func() { <-block })
		return verifyHash(path)
	}
	// The first catalog starts the stalled pass; the rest fill the
	// queue without waiting for any pass.
	send := func(version int) error {
		signed, err := catalog.Sign(
			catalog.Document{Version: version, Models: f.entries},
			f.priv)
		if err != nil {
			t.Fatal(err)
		}
		return f.store.SetCatalog(
			signed.Version, signed.Catalog, signed.Signature)
	}
	if err := send(1); err != nil {
		t.Fatalf("first catalog: %v", err)
	}
	enqueued := 1
	var lastErr error
	for v := 2; v < 40; v++ {
		if err := send(v); err != nil {
			lastErr = err
			break
		}
		enqueued++
	}
	close(block)
	if lastErr == nil || !strings.Contains(lastErr.Error(),
		"queue full") {
		t.Fatalf("overflow: %v", lastErr)
	}
	// The worker runs a pass for every accepted job, and the last
	// pass banks the stamps to disk. Wait for it to drain, or the
	// worker's stamp write races the temp-dir cleanup.
	ctx, cancel := context.WithTimeout(context.Background(),
		10*time.Second)
	defer cancel()
	if !f.store.WaitPass(ctx, uint64(enqueued-1)) {
		t.Fatal("the verification passes never drained")
	}
}

// A pass superseded mid-hash: the newer catalog was accepted while
// the older pass ran, and the older results are dropped.
func TestSupersededMidHash(t *testing.T) {
	buf := &safeBuffer{}
	f := newFixtureWithLog(t, slog.New(slog.NewTextHandler(buf, nil)))
	block := make(chan struct{})
	var once sync.Once
	f.hashes.inner = func(path string) (string, error) {
		once.Do(func() { <-block })
		return verifyHash(path)
	}
	send := func(version int) error {
		signed, err := catalog.Sign(
			catalog.Document{Version: version, Models: f.entries},
			f.priv)
		if err != nil {
			t.Fatal(err)
		}
		return f.store.SetCatalog(
			signed.Version, signed.Catalog, signed.Signature)
	}
	if err := send(1); err != nil {
		t.Fatalf("first catalog: %v", err)
	}
	if err := send(2); err != nil {
		t.Fatalf("second catalog: %v", err)
	}
	close(block)
	// persistStamps writes the stamp cache after the verified set
	// moves, so a Verified-only wait can return while the worker is
	// still writing into the temp dir, racing this test's TempDir
	// cleanup. The pass count moves only after persistStamps, so
	// waiting for both passes (the superseded v1 and the applied v2)
	// leaves the worker idle before cleanup.
	testutil.Poll(t, "both catalog passes to complete", 5*time.Second,
		func() bool { return f.store.Passes() >= 2 })
	if _, _, ok := f.store.Verified("mock-8b-q4"); !ok {
		t.Fatal("the superseding catalog never verified")
	}
	if !strings.Contains(buf.String(), "superseded") {
		t.Fatalf("no supersede note: %s", buf.String())
	}
}

func TestHashFileFaults(t *testing.T) {
	if _, err := verify.HashFile(
		filepath.Join(t.TempDir(), "gone")); err == nil {
		t.Fatal("missing file hashed")
	}
	if _, err := verify.HashFile(t.TempDir()); err == nil {
		t.Fatal("directory hashed")
	}
}
