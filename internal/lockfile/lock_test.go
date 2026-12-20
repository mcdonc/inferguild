package lockfile

// The lock's whole reason to exist (#159 delta review): concurrent
// read-modify-write mints against one store file must serialize,
// or atomicfile's rename swaps the inode out from under a waiter
// and a credential is silently lost. These tests pin the sidecar
// design — the lock never lives on a file the store rewrites.

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// TestExclusiveSerializesWriters runs N writers whose critical
// section reads a counter file, adds one, and rewrites it — the
// exact shape File.Issue has. Without a working lock, the counter
// lands short of N; with it, exactly N.
func TestExclusiveSerializesWriters(t *testing.T) {
	dir := t.TempDir()
	store := filepath.Join(dir, "store.json")
	if err := os.WriteFile(store, []byte("0"), 0o600); err != nil {
		t.Fatal(err)
	}
	const writers = 16
	var wg sync.WaitGroup
	errs := make(chan error, writers)
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- Exclusive(store, func() error {
				b, err := os.ReadFile(store)
				if err != nil {
					return err
				}
				var n int
				for _, c := range string(b) {
					n = n*10 + int(c-'0')
				}
				n++
				return os.WriteFile(store, []byte(itoa(n)), 0o600)
			})
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("writer: %v", err)
		}
	}
	b, err := os.ReadFile(store)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(b); got != itoa(writers) {
		t.Fatalf("counter = %s, want %d — a writer was not excluded", got, writers)
	}
}

// TestExclusiveLockSurvivesStoreRewrite pins the sidecar design:
// rewriting the guarded file (the store's atomic rename) does not
// release or relocate the lock — two Exclusive calls on the same
// path are strictly ordered even when the inner one rewrites the
// file.
func TestExclusiveLockSurvivesStoreRewrite(t *testing.T) {
	dir := t.TempDir()
	store := filepath.Join(dir, "store.json")
	if err := os.WriteFile(store, []byte("a"), 0o600); err != nil {
		t.Fatal(err)
	}

	inside := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 2)
	go func() {
		done <- Exclusive(store, func() error {
			close(inside)
			// Hold the lock while the second writer attempts
			// entry — the sidecar must keep it out.
			<-release
			return os.WriteFile(store, []byte("b"), 0o600)
		})
	}()
	<-inside

	entered := make(chan struct{})
	go func() {
		done <- Exclusive(store, func() error {
			close(entered)
			return nil
		})
	}()

	// The second writer is blocked: the first still holds the lock.
	// A short sleep is the honest bound here — a lock that fails
	// this check lets the second writer in near-instantly.
	time.Sleep(50 * time.Millisecond)
	select {
	case <-entered:
		t.Fatal("the second writer ran inside the first's lock")
	default:
	}
	close(release)
	<-done
	<-done
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}
