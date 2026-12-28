package lockfile

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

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
	if err := <-done; err != nil {
		t.Errorf("first writer: %v", err)
	}
	if err := <-done; err != nil {
		t.Errorf("second writer: %v", err)
	}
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

// TestExclusiveSurvivesCrashedWriter pins the lock's crash story
// across a real process boundary: a writer killed while holding the
// lock releases it, and the next writer proceeds. The package's
// claim is that "a crashed writer cannot wedge the store" — flock
// dies with the process — and this proves it with a real death, not
// an in-process stand-in: the child (this test binary re-run with an
// env marker) takes the lock, prints its marker from inside the
// lock, and never returns; the parent confirms the lock holds, kills
// the child, and the blocked writer proceeds.
func TestExclusiveSurvivesCrashedWriter(t *testing.T) {
	const holdEnv = "LOCKFILE_CRASH_CHILD"
	if os.Getenv(holdEnv) == "1" {
		// The child's whole job: take the lock through the public
		// surface, announce it from inside the lock, and stay alive
		// holding it until the parent kills us. The block is a timer
		// sleep, not select{}: the runtime's deadlock detector kills
		// a process whose goroutines are all asleep, and this child
		// dying on its own would release the lock before the parent
		// ever tested it.
		_ = Exclusive(os.Getenv("LOCKFILE_CRASH_PATH"), func() error {
			fmt.Fprintln(os.Stdout, "locked")
			for {
				time.Sleep(time.Hour)
			}
		})
		return
	}

	dir := t.TempDir()
	store := filepath.Join(dir, "store.json")
	if err := os.WriteFile(store, []byte("a"), 0o600); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(os.Args[0],
		"-test.run=^TestExclusiveSurvivesCrashedWriter$")
	cmd.Env = append(os.Environ(), holdEnv+"=1", "LOCKFILE_CRASH_PATH="+store)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	// The child must not outlive the test on any path: if a check
	// below fails before the explicit kill, the deferred kill+wait
	// reaps it. On the success path both are no-ops on a dead child.
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()
	marker := bufio.NewScanner(stdout)
	marker.Scan()
	if marker.Text() != "locked" {
		t.Fatalf("the child never took the lock: %q %v", marker.Text(), marker.Err())
	}

	// The parent's writer blocks behind the child's lock.
	done := make(chan error, 1)
	go func() { done <- Exclusive(store, func() error { return nil }) }()
	select {
	case err := <-done:
		t.Fatalf("Exclusive acquired the lock while the child holds it: %v", err)
	case <-time.After(200 * time.Millisecond):
	}

	// Kill the child: the lock dies with the process.
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Exclusive after the crash: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the lock wedged after the writer's death — a crashed " +
			"writer must not wedge the store")
	}
}

func TestLockRefusesAClosedFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f.lock")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o666)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := lock(f); err == nil {
		t.Fatal("a lock on a closed file succeeded")
	}
}
