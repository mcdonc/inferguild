package main

import (
	"bufio"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
)

// TestServeConversation drives one full SMTP conversation: the
// greet, EHLO/HELO, the no-ops, an unknown command, MAIL, RCPT, a
// DATA body, and QUIT.
func TestServeConversation(t *testing.T) {
	a, b := net.Pipe()
	defer b.Close()
	var f strings.Builder
	var mu sync.Mutex
	done := make(chan error, 1)
	go func() { done <- serve(a, &f, &mu) }()

	r := bufio.NewReader(b)
	readLine := func() string {
		line, err := r.ReadString('\n')
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		return strings.TrimSpace(line)
	}
	expect := func(want string, cmd string) {
		t.Helper()
		if resp := readLine(); !strings.HasPrefix(resp, want) {
			t.Errorf("%s: resp = %q, want %s", cmd, resp, want)
		}
	}

	if greet := readLine(); !strings.HasPrefix(greet, "220") {
		t.Errorf("greet = %q", greet)
	}
	fmt.Fprintln(b, "EHLO client")
	expect("250", "EHLO")
	fmt.Fprintln(b, "RSET")
	expect("250", "RSET")
	fmt.Fprintln(b, "NOOP")
	expect("250", "NOOP")
	fmt.Fprintln(b, "FROB")
	expect("250", "unknown")
	fmt.Fprintln(b, "MAIL FROM:<a@b>")
	expect("250", "MAIL")
	fmt.Fprintln(b, "RCPT TO:<c@d>")
	expect("250", "RCPT")
	fmt.Fprintln(b, "DATA")
	expect("354", "DATA")
	fmt.Fprintln(b, "hello")
	fmt.Fprintln(b, "world")
	fmt.Fprintln(b, ".")
	expect("250", "DATA end")
	fmt.Fprintln(b, "QUIT")
	expect("221", "QUIT")

	if err := <-done; err != nil {
		t.Errorf("serve: %v", err)
	}
	if !strings.Contains(f.String(), "hello\nworld") {
		t.Errorf("mail = %q", f.String())
	}
}

// TestServeHangUp: a client that hangs up mid-conversation — the
// scanner ends cleanly and serve returns the scanner's error.
func TestServeHangUp(t *testing.T) {
	a, b := net.Pipe()
	var f strings.Builder
	var mu sync.Mutex
	done := make(chan error, 1)
	go func() { done <- serve(a, &f, &mu) }()

	r := bufio.NewReader(b)
	if _, err := r.ReadString('\n'); err != nil {
		t.Fatalf("greet: %v", err)
	}
	fmt.Fprintln(b, "EHLO client")
	_ = b.Close()

	if err := <-done; err != nil {
		t.Errorf("serve: %v", err)
	}
}
