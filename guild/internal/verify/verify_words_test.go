package verify_test

import (
	"bytes"
	"context"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/guild/internal/verify"
	"github.com/mcdonc/inferguild/protocol"
)

// safeBuffer is a bytes.Buffer ordered by a mutex. The store's
// worker goroutine writes log lines to it while the pass runs, and
// the pins read it back after the pass lands: the read and the
// worker's end-of-pass write share no happens-before edge, so the
// unsynchronized buffer is a data race the race detector finds.
// The mutex orders the accesses. A line the worker writes after
// the pass's completion broadcast may or may not be in the buffer
// by the time the pins read — nothing asserts on those lines, and
// each store gets its own buffer so one store's trailing line can
// never land in the next one's.
type safeBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *safeBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *safeBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func wordStore(
	t *testing.T,
	f *fixture,
	loc verify.ModelLoc,
	buf *safeBuffer,
) *verify.Store {
	t.Helper()
	loc.ID = "mock-8b-q4"
	if loc.Base == "" {
		loc.Base = f.dir
	}
	store, err := verify.New(verify.Config{
		KeyPath: filepath.Join(f.dir, "guild.pub"),
		Models:  []verify.ModelLoc{loc},
		Hash:    f.hashes.hash,
		Log:     slog.New(slog.NewTextHandler(buf, nil)),
	})
	if err != nil {
		t.Fatalf("verify.New: %v", err)
	}
	return store
}

func acceptAndVerify(t *testing.T, store *verify.Store, f *fixture) {
	t.Helper()
	signed := f.mustSign(1, f.entries)
	passes := store.Passes()
	if err := store.SetCatalog(
		signed.Version,
		signed.Catalog,
		signed.Signature,
	); err != nil {
		t.Fatalf("SetCatalog: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if !store.WaitPass(ctx, passes) {
		t.Fatal("the verification pass never landed")
	}
}

func refusalsNamed(t *testing.T, buf *safeBuffer, want ...string) {
	t.Helper()
	log := buf.String()
	if !strings.Contains(log, "model not verified") {
		t.Fatalf("no refusal line in the log:\n%s", log)
	}
	for _, w := range want {
		if !strings.Contains(log, w) {
			t.Errorf(
				"the refusal log did not name %q:\n%s", w, log,
			)
		}
	}
}

func TestDeclaredRungWordCheck(t *testing.T) {
	f := newFixture(t)

	var buf safeBuffer
	store := wordStore(t, f, verify.ModelLoc{Quant: "q8_0"}, &buf)
	acceptAndVerify(t, store, f)
	if _, _, ok := store.Verified("mock-8b-q4"); ok {
		t.Error("a config quant contradicting the entry verified")
	}
	refusalsNamed(t, &buf, "q8_0", "q4_0")

	var buf2 safeBuffer
	store = wordStore(t, f, verify.ModelLoc{Context: 4096}, &buf2)
	acceptAndVerify(t, store, f)
	if _, _, ok := store.Verified("mock-8b-q4"); ok {
		t.Error("a config context smaller than the entry verified")
	}
	refusalsNamed(t, &buf2, "4096", "8192")

	var buf3 safeBuffer
	store = wordStore(t, f, verify.ModelLoc{Context: 16384}, &buf3)
	acceptAndVerify(t, store, f)
	if _, _, ok := store.Verified("mock-8b-q4"); ok {
		t.Error("a config context larger than the entry verified")
	}
	refusalsNamed(t, &buf3, "16384", "8192")

	store = wordStore(
		t,
		f,
		verify.ModelLoc{Quant: "q4_0", Context: 8192},
		&safeBuffer{},
	)
	acceptAndVerify(t, store, f)
	digest, assurance, ok := store.Verified("mock-8b-q4")
	if !ok || assurance != protocol.AssuranceDeclared || digest != "" {
		t.Errorf(
			"matching words: ok=%v assurance=%q digest=%q, want the declared rung",
			ok,
			assurance,
			digest,
		)
	}

	store = wordStore(
		t,
		f,
		verify.ModelLoc{Quant: "Q4_0"},
		&safeBuffer{},
	)
	acceptAndVerify(t, store, f)
	if _, _, ok := store.Verified("mock-8b-q4"); !ok {
		t.Error("a case-variant of the entry's quant refused")
	}

	store = wordStore(t, f, verify.ModelLoc{}, &safeBuffer{})
	acceptAndVerify(t, store, f)
	if _, assurance, ok := store.Verified("mock-8b-q4"); !ok ||
		assurance != protocol.AssuranceDeclared {
		t.Errorf(
			"absent words: assurance=%q ok=%v, want the declared rung",
			assurance,
			ok,
		)
	}
}

func TestHashRungWordCheck(t *testing.T) {
	f := newFixture(t)

	var buf safeBuffer
	store := wordStore(
		t,
		f,
		verify.ModelLoc{Container: "gguf", Context: 1024},
		&buf,
	)
	acceptAndVerify(t, store, f)
	if _, _, ok := store.Verified("mock-8b-q4"); ok {
		t.Error("a hash-verified model with a contradicting context verified")
	}
	refusalsNamed(t, &buf, "1024", "8192")

	store = wordStore(
		t,
		f,
		verify.ModelLoc{Container: "gguf", Context: 8192},
		&safeBuffer{},
	)
	acceptAndVerify(t, store, f)
	digest, assurance, ok := store.Verified("mock-8b-q4")
	if !ok || assurance != protocol.AssuranceHashVerified || digest == "" {
		t.Errorf(
			"matching context: ok=%v assurance=%q digest=%q, want hash-verified",
			ok,
			assurance,
			digest,
		)
	}

	store = wordStore(
		t,
		f,
		verify.ModelLoc{Container: "gguf", Quant: "q8_0", Context: 8192},
		&safeBuffer{},
	)
	acceptAndVerify(t, store, f)
	if _, assurance, ok := store.Verified("mock-8b-q4"); !ok ||
		assurance != protocol.AssuranceHashVerified {
		t.Errorf(
			"verified bytes under a stale entry quant: ok=%v assurance=%q, "+
				"want hash-verified — the hash rung overrides the word check",
			ok,
			assurance,
		)
	}
}
