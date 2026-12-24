package verify_test

// The word check's pins (#147): a config word contradicting the
// signed entry refuses the model — both words at the declared rung,
// context at the hash rung too, where the bytes pin the weights but
// not the window. Matching (or absent) words serve as before, and
// the hash rung overrides the quant word check: verified bytes serve
// even against a stale entry word — the entry is the founder's to
// correct, not the member's to out-argue with a contradicting
// config.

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

func (s *safeBuffer) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.b.Reset()
}

// wordStore builds a store over the fixture's catalog whose one
// model loc carries the words under test, logging refusals into buf
// so the pins can assert the refusal line names both words.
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

// acceptAndVerify feeds the fixture's entries to the store and waits
// out the pass, so the verdict is readable when it returns.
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

// refusalsNamed checks that one refusal line named both words — the
// operator fixes the config from the journal alone.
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

// TestDeclaredRungWordCheck pins the declared rung's word check
// (#147): a config quant or context contradicting the signed entry
// refuses the model, the refusal log naming both words; matching
// words serve exactly as before; and an absent word claims nothing,
// so the entry's word governs alone.
func TestDeclaredRungWordCheck(t *testing.T) {
	f := newFixture(t)

	// A contradicting quant refuses, naming both words.
	var buf safeBuffer
	store := wordStore(t, f, verify.ModelLoc{Quant: "q8_0"}, &buf)
	acceptAndVerify(t, store, f)
	if _, _, ok := store.Verified("mock-8b-q4"); ok {
		t.Error("a config quant contradicting the entry verified")
	}
	refusalsNamed(t, &buf, "q8_0", "q4_0")

	// A contradicting context refuses too — smaller included: the
	// entry's number is the routing contract, and a node serving
	// less breaks the requests it routes. Exact match, decided.
	// A fresh buffer per store: the previous store's trailing line
	// may land after the pass landed, and must not ride into this
	// store's reads.
	var buf2 safeBuffer
	store = wordStore(t, f, verify.ModelLoc{Context: 4096}, &buf2)
	acceptAndVerify(t, store, f)
	if _, _, ok := store.Verified("mock-8b-q4"); ok {
		t.Error("a config context smaller than the entry verified")
	}
	refusalsNamed(t, &buf2, "4096", "8192")

	// A larger context contradicts the same way.
	var buf3 safeBuffer
	store = wordStore(t, f, verify.ModelLoc{Context: 16384}, &buf3)
	acceptAndVerify(t, store, f)
	if _, _, ok := store.Verified("mock-8b-q4"); ok {
		t.Error("a config context larger than the entry verified")
	}
	refusalsNamed(t, &buf3, "16384", "8192")

	// Matching words serve as before — the honest case changes
	// nothing.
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

	// Quant compares case-insensitively, the way every other quant
	// reader treats the word.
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

	// An absent word claims nothing: the entry's word governs alone,
	// and the model serves at the declared rung.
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

// TestHashRungWordCheck pins the hash rung's half of the word check
// (#147): the context word is checked at the byte rung too — the
// bytes pin the weights, not the window — while the quant word is
// not: different quant means different bytes, so the hashes already
// arbitrate it, and verified weights serve even against a stale
// entry word.
func TestHashRungWordCheck(t *testing.T) {
	f := newFixture(t)

	// A contradicting context refuses a hash-verified model: same
	// weights, smaller window, the words decide.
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

	// The matching context serves hash-verified as before.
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

	// A stale entry quant word does not un-serve verified bytes: the
	// hash rung overrides the word check, and the founder corrects
	// the entry instead.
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
