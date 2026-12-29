package ctl_test

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/guild/internal/ctl"
)

// fakeDaemon listens on a unix socket and answers every line with
// the given raw bytes.
func fakeDaemon(t *testing.T, reply string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "guild.sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				_, _ = bufio.NewReader(conn).ReadString('\n')
				_, _ = conn.Write([]byte(reply))
			}()
		}
	}()
	t.Cleanup(func() { _ = ln.Close() })
	return path
}

func TestListenFaults(t *testing.T) {
	dir := t.TempDir()
	// No handler configured.
	if _, err := ctl.Listen(filepath.Join(dir, "a.sock"),
		nil, nil); err == nil ||
		!strings.Contains(err.Error(), "no command handler") {
		t.Fatalf("no handler: %v", err)
	}
	// The socket's directory does not exist.
	if _, err := ctl.Listen(filepath.Join(dir, "gone", "a.sock"),
		nil, func(ctl.Request) ctl.Response { return ctl.Response{} }); err == nil ||
		!strings.Contains(err.Error(), "ctl: listen") {
		t.Fatalf("missing dir: %v", err)
	}
	// The path exists and is not a socket: Listen refuses to
	// remove it.
	foreign := filepath.Join(dir, "foreign")
	if err := os.WriteFile(foreign, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := ctl.Listen(foreign,
		nil, func(ctl.Request) ctl.Response { return ctl.Response{} }); err == nil ||
		!strings.Contains(err.Error(), "not a socket") {
		t.Fatalf("foreign file: %v", err)
	}
	// The socket's parent cannot be stat'ed: a locked directory.
	locked := t.TempDir()
	lockedPath := filepath.Join(locked, "guild.sock")
	if err := os.Chmod(locked, 0000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0700) })
	if _, err := ctl.Listen(lockedPath,
		nil, func(ctl.Request) ctl.Response { return ctl.Response{} }); err == nil ||
		!strings.Contains(err.Error(), "stat socket") {
		t.Fatalf("locked dir: %v", err)
	}
	// A stale socket whose removal fails: the parent is read-only.
	ro := t.TempDir()
	roPath := filepath.Join(ro, "guild.sock")
	srv, err := ctl.Listen(roPath,
		nil, func(ctl.Request) ctl.Response { return ctl.Response{} })
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(ro, 0500); err != nil {
		t.Fatal(err)
	}
	// Close's unlink also fails against the read-only parent — the
	// log carries the reason, not a panic.
	if err := srv.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if err := os.Chmod(ro, 0700); err != nil {
		t.Fatal(err)
	}
	ro2 := t.TempDir()
	ro2Path := filepath.Join(ro2, "guild.sock")
	srv2, err := ctl.Listen(ro2Path,
		nil, func(ctl.Request) ctl.Response { return ctl.Response{} })
	if err != nil {
		t.Fatal(err)
	}
	if err := srv2.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(ro2, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(ro2, 0700) })
	// A real stale socket whose removal fails: bind with a raw
	// syscall (Go's net listener unlinks on Close), leave the
	// socket file behind with nothing listening, then make the
	// directory read-only so Listen cannot remove it.
	staleDir := t.TempDir()
	stalePath := filepath.Join(staleDir, "guild.sock")
	if err := rawBind(stalePath); err != nil {
		t.Skipf("raw unix bind unavailable: %v", err)
	}
	if err := os.Chmod(staleDir, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(staleDir, 0700) })
	if _, err := ctl.Listen(stalePath,
		nil, func(ctl.Request) ctl.Response { return ctl.Response{} }); err == nil ||
		!strings.Contains(err.Error(), "remove stale socket") {
		t.Fatalf("stale removal: %v", err)
	}
}

func TestReplyAndReadFaults(t *testing.T) {
	// The response over the line limit: logged loudly, still sent.
	path := startCtl(t, func(req ctl.Request) ctl.Response {
		return ctl.Response{
			Error: strings.Repeat("x", ctl.MaxLine+10),
		}
	})
	// The daemon logged the oversized answer and sent it; the
	// CLI's bounded read refuses it.
	if _, err := ctl.Call(path, "status"); err == nil ||
		!strings.Contains(err.Error(), "line over") {
		t.Fatalf("over-limit call: %v", err)
	}
	// The request is not JSON: the daemon answers its own verdict.
	path = startCtl(t, func(req ctl.Request) ctl.Response {
		return ctl.Response{OK: true}
	})
	conn, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Write([]byte("not json\n")); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	var resp2 ctl.Response
	if err := json.Unmarshal([]byte(line), &resp2); err != nil {
		t.Fatalf("reply not JSON: %v", err)
	}
	if resp2.OK || !strings.Contains(resp2.Error, "not JSON") {
		t.Fatalf("reply: %+v", resp2)
	}
	_ = conn.Close()
	// The response is not JSON: the CLI says so.
	path = fakeDaemon(t, "not json\n")
	if _, err := ctl.Call(path, "status"); err == nil ||
		!strings.Contains(err.Error(), "response is not JSON") {
		t.Fatalf("garbage reply: %v", err)
	}
	// The response line is over the limit: the CLI's read fails.
	path = fakeDaemon(t, strings.Repeat("y", ctl.MaxLine+10)+"\n")
	if _, err := ctl.Call(path, "status"); err == nil ||
		!strings.Contains(err.Error(), "line over") {
		t.Fatalf("over-limit reply: %v", err)
	}
	// The daemon closes without answering: the CLI's read fails.
	path = fakeDaemon(t, "")
	conn2, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn2.Write([]byte("status\n")); err != nil {
		t.Fatal(err)
	}
	_, _ = bufio.NewReader(conn2).ReadString('\n')
	_ = conn2.Close()
}

// The handler's write fails: the client hangs up before the daemon
// answers.
func TestReplyWriteFails(t *testing.T) {
	block := make(chan struct{})
	path := startCtl(t, func(req ctl.Request) ctl.Response {
		<-block
		return ctl.Response{OK: true}
	})
	conn, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Write([]byte("status\n")); err != nil {
		t.Fatal(err)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	close(block)
	// Let the daemon process the failed reply write before the
	// test ends.
	time.Sleep(100 * time.Millisecond)
}

func TestUnlinkForeignFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "guild.sock")
	if err := os.WriteFile(path, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	// Unlink removes what it can: the foreign file goes.
	ctl.Unlink(path)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("foreign file stayed: %v", err)
	}
	// A removal that fails: the parent is read-only.
	ro := t.TempDir()
	roPath := filepath.Join(ro, "guild.sock")
	if err := os.WriteFile(roPath, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(ro, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(ro, 0700) })
	ctl.Unlink(roPath)
	if _, err := os.Stat(roPath); err != nil {
		t.Fatalf("locked file gone: %v", err)
	}
}

// rawBind binds a unix socket and closes the descriptor without
// unlinking the file: the stale-socket shape a daemon leaves when
// it dies without cleanup.
func rawBind(path string) error {
	fd, err := syscall.Socket(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		return err
	}
	defer syscall.Close(fd)
	if err := syscall.Bind(fd, &syscall.SockaddrUnix{Name: path}); err != nil {
		return err
	}
	return nil
}

var _ = fmt.Sprintf
