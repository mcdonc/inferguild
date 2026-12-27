package atomicfile

import (
	"bytes"
	"errors"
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

// errInjected is the error the fake temp file fails with. The real
// failure paths (chmod, write, fsync, close on an open file) do not
// fail on demand from userspace, so the tests inject the failure
// through the tempFile seam instead.
var errInjected = errors.New("injected failure")

// fakeTemp is a tempFile that fails at the stage named by failAt;
// every other call succeeds. Write emulates the real file's write
// (the bytes land at the temp name), and calls records the order of
// the stages the run reached.
type fakeTemp struct {
	name   string
	failAt string
	calls  []string
	closes int
}

func (f *fakeTemp) Name() string { return f.name }

func (f *fakeTemp) Chmod(os.FileMode) error {
	f.calls = append(f.calls, "chmod")
	if f.failAt == "chmod" {
		return errInjected
	}
	return nil
}

func (f *fakeTemp) Write(b []byte) (int, error) {
	f.calls = append(f.calls, "write")
	if f.failAt == "write" {
		return 0, errInjected
	}
	if err := os.WriteFile(f.name, b, 0o600); err != nil {
		return 0, err
	}
	return len(b), nil
}

func (f *fakeTemp) Sync() error {
	f.calls = append(f.calls, "sync")
	if f.failAt == "sync" {
		return errInjected
	}
	return nil
}

func (f *fakeTemp) Close() error {
	f.calls = append(f.calls, "close")
	f.closes++
	if f.failAt == "close" {
		return errInjected
	}
	return nil
}

// TestCommitFailurePathsRemoveTheTempFile pins the failure paths
// between the temp file's creation and the rename: each stage that
// fails reports its own wrapped error, closes the file exactly once
// when it can, stops the sequence at the failing stage, and leaves
// no temp file and no target behind — the deferred remove is the
// only cleanup path.
func TestCommitFailurePathsRemoveTheTempFile(t *testing.T) {
	for _, tc := range []struct {
		stage   string
		wantErr string
		want    []string // the stages the run reached
	}{
		{"chmod", "atomicfile: chmod",
			[]string{"chmod", "close"}},
		{"write", "atomicfile: write",
			[]string{"chmod", "write", "close"}},
		{"sync", "atomicfile: fsync",
			[]string{"chmod", "write", "sync", "close"}},
		{"close", "atomicfile: close",
			[]string{"chmod", "write", "sync", "close"}},
	} {
		t.Run(tc.stage, func(t *testing.T) {
			dir := t.TempDir()
			tmpPath := filepath.Join(dir, "tmp-seeded")
			target := filepath.Join(dir, "target")
			if err := os.WriteFile(tmpPath, []byte("seed"), 0o600); err != nil {
				t.Fatalf("seed: %v", err)
			}
			f := &fakeTemp{name: tmpPath, failAt: tc.stage}
			err := commit(f, []byte("payload"), 0o600, target)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error %v, want it to name %q", err, tc.wantErr)
			}
			if !errors.Is(err, errInjected) {
				t.Fatalf("error %v does not wrap the injected failure", err)
			}
			if strings.Join(f.calls, " ") != strings.Join(tc.want, " ") {
				t.Fatalf("stages reached = %v, want %v", f.calls, tc.want)
			}
			if f.closes != 1 {
				t.Fatalf("Close called %d times, want exactly 1", f.closes)
			}
			if _, err := os.Stat(tmpPath); !os.IsNotExist(err) {
				t.Fatalf("the temp file survived the failure path: %v", err)
			}
			if _, err := os.Stat(target); !os.IsNotExist(err) {
				t.Fatalf("the target appeared before any rename: %v", err)
			}
		})
	}
}

// TestCommitSuccessRenamesTheTempIntoPlace is the happy path through
// the seam: the four stages run in order, the rename commits the
// payload, and the deferred remove is a no-op once the file is gone.
func TestCommitSuccessRenamesTheTempIntoPlace(t *testing.T) {
	dir := t.TempDir()
	tmpPath := filepath.Join(dir, "tmp-seeded")
	target := filepath.Join(dir, "target")
	f := &fakeTemp{name: tmpPath}

	if err := commit(f, []byte("payload"), 0o600, target); err != nil {
		t.Fatalf("commit: %v", err)
	}
	want := "chmod write sync close"
	if got := strings.Join(f.calls, " "); got != want {
		t.Fatalf("stages reached = %q, want %q", got, want)
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("read target: %v", err)
	}
	if string(got) != "payload" {
		t.Fatalf("target holds %q, want %q", got, "payload")
	}
	if _, err := os.Stat(tmpPath); !os.IsNotExist(err) {
		t.Fatalf("the temp file survived the rename: %v", err)
	}
}

// TestWriteTempFileFailure pins the first failure path: when the
// temp file cannot be created, Write reports it and the directory
// stays empty — nothing was created, nothing was touched.
func TestWriteTempFileFailure(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "no-such-dir", "target")

	err := Write(missing, []byte("x"))
	if err == nil || !strings.Contains(err.Error(),
		"atomicfile: temp file beside") {
		t.Fatalf("error %v, want the temp file's refusal", err)
	}
	if ents := dirEntries(t, dir); len(ents) != 0 {
		t.Fatalf("dir holds %v; want empty — nothing was created", ents)
	}
}

func TestDirOf(t *testing.T) {
	for _, tc := range []struct {
		path string
		want string
	}{
		{"file", "."},
		{"a/file", "a"},
		{"/file", "/"},
		{"/a/b/file", "/a/b"},
		{"", "."},
	} {
		if got := dirOf(tc.path); got != tc.want {
			t.Errorf("dirOf(%q) = %q, want %q", tc.path, got, tc.want)
		}
	}
}
