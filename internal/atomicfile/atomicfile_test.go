package atomicfile

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// dirEntries lists the directory's file names, sorted — the leak
// checks read it.
func dirEntries(t *testing.T, dir string) []string {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	out := make([]string, 0, len(ents))
	for _, e := range ents {
		out = append(out, e.Name())
	}
	return out
}

func TestWriteRoundTripLeavesNoTempFiles(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "tokens.json")

	for _, body := range []string{`{"first":1}`, `{"second":2}`} {
		if err := Write(path, []byte(body)); err != nil {
			t.Fatalf("Write(%s): %v", body, err)
		}
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("ReadFile: %v", err)
		}
		if string(got) != body {
			t.Fatalf("read back %q, want %q", got, body)
		}
	}
	ents := dirEntries(t, dir)
	if len(ents) != 1 || ents[0] != "tokens.json" {
		t.Fatalf("dir holds %v; want only the target — every write's temp "+
			"file is renamed away or removed", ents)
	}
}

// TestWriteRenameFailureLeavesTargetIntact stands in for the crash
// between write and rename: the failure the deferred cleanup exists
// for is a rename that never lands. With the target in the way, the
// rename fails, the old content survives untouched, and no temp
// file leaks into the directory.
func TestWriteRenameFailureLeavesTargetIntact(t *testing.T) {
	dir := t.TempDir()
	// The target is a directory holding a file: a rename of a file
	// onto it fails, and the failure path must clean up after itself.
	target := filepath.Join(dir, "tokens.json")
	if err := os.Mkdir(target, 0o755); err != nil {
		t.Fatalf("mkdir target: %v", err)
	}
	if err := os.WriteFile(filepath.Join(target, "inside"),
		[]byte("x"), 0o600); err != nil {
		t.Fatalf("seed inside: %v", err)
	}

	if err := Write(target, []byte(`{"new":1}`)); err == nil {
		t.Fatal("Write onto a directory: want the rename's refusal")
	}
	if _, err := os.Stat(filepath.Join(target, "inside")); err != nil {
		t.Fatalf("the blocked target's contents changed: %v", err)
	}
	for _, name := range dirEntries(t, dir) {
		if strings.HasPrefix(name, "tmp-") {
			t.Fatalf("a temp file leaked into the directory: %s", name)
		}
	}
}

// TestWriteConcurrentNeverTorn pins the rename's atomics under load:
// writers racing on one path each swap in one complete payload — a
// reader never sees a half-written file, and the final content is
// one writer's whole payload, never a splice. This is the
// two-daemon-sharing-a-store shape at the file level; the
// read-modify-write serialization above it is the lockfile's job.
func TestWriteConcurrentNeverTorn(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "store")
	initial := []byte("initial")
	if err := Write(path, initial); err != nil {
		t.Fatalf("seed Write: %v", err)
	}

	const writers = 16
	payloads := make([][]byte, writers)
	for i := range payloads {
		// A payload of one repeated byte, tagged by length: a torn
		// read (bytes of two payloads spliced) cannot match any of
		// them, and a zero-length read cannot match any either.
		payloads[i] = bytes.Repeat([]byte{byte('A' + i)}, 4096)
	}

	var wg sync.WaitGroup
	errs := make(chan error, writers+1)
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := Write(path, payloads[i]); err != nil {
				errs <- fmt.Errorf("writer %d: %w", i, err)
			}
		}()
	}
	// A reader races the writers: every complete read is the initial
	// content or one whole payload — never a splice, never empty.
	stop := make(chan struct{})
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		for {
			select {
			case <-stop:
				return
			default:
			}
			got, err := os.ReadFile(path)
			if err != nil {
				errs <- fmt.Errorf("reader: %w", err)
				return
			}
			if bytes.Equal(got, initial) {
				continue
			}
			match := false
			for _, p := range payloads {
				if bytes.Equal(got, p) {
					match = true
					break
				}
			}
			if !match {
				errs <- fmt.Errorf("reader saw a torn file: %d bytes", len(got))
				return
			}
		}
	}()
	wg.Wait()
	// The final read observes the last swap; then the reader stops.
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("final ReadFile: %v", err)
	}
	close(stop)
	<-readerDone
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	match := false
	for _, p := range payloads {
		if bytes.Equal(got, p) {
			match = true
		}
	}
	if !match {
		t.Fatalf("final content is not any writer's whole payload (%d bytes)",
			len(got))
	}
}

func TestWriteModeStampsMode(t *testing.T) {
	dir := t.TempDir()
	secret := filepath.Join(dir, "secret")
	public := filepath.Join(dir, "public")

	if err := Write(secret, []byte("bearer")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := WriteMode(public, []byte("catalog"), 0o644); err != nil {
		t.Fatalf("WriteMode: %v", err)
	}
	for _, tc := range []struct {
		path string
		want os.FileMode
	}{
		{secret, 0o600},
		{public, 0o644},
	} {
		st, err := os.Stat(tc.path)
		if err != nil {
			t.Fatalf("stat %s: %v", tc.path, err)
		}
		if st.Mode().Perm() != tc.want {
			t.Fatalf("%s mode = %o, want %o", tc.path, st.Mode().Perm(), tc.want)
		}
	}
}
