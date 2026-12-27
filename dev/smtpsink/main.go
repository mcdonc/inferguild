// smtpsink is the lanes' scratch SMTP relay: a listener that
// accepts any conversation, appends every message it accepts to one
// file, and answers 250 to everything. No TLS, no auth, no
// validation — internal/mail's plain-text fallback is the shape it
// serves, and the lanes grep the file for the mails they waited
// for. Run: smtpsink --addr 127.0.0.1:2525 --out /tmp/mail.log
package main

import (
	"bufio"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"strings"
	"sync"
)

func main() {
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	addr := flag.String("addr", "127.0.0.1:2525", "listen address")
	out := flag.String("out", "", "file the accepted messages append to")
	flag.Parse()
	if *out == "" {
		log.Error("smtpsink: --out is required")
		os.Exit(1)
	}
	f, err := os.OpenFile(*out, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		log.Error("smtpsink: opening the out file", "err", err)
		os.Exit(1)
	}
	// The accept loop never returns and every failure path is
	// an os.Exit, so no deferred close would ever run; the
	// process exit closes the fd.
	var mu sync.Mutex
	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		log.Error("smtpsink: the listen failed", "err", err)
		os.Exit(1)
	}
	log.Info("smtpsink: listening", "addr", *addr, "out", *out)
	for {
		c, err := ln.Accept()
		if err != nil {
			log.Error("smtpsink: the accept failed", "err", err)
			os.Exit(1)
		}
		go func() {
			defer c.Close()
			if err := serve(c, f, &mu); err != nil {
				log.Error("smtpsink: the conversation failed", "err", err)
			}
		}()
	}
}

// serve drives one conversation: greet, answer every command with
// 250, capture DATA bodies into the out file, close on QUIT. A
// client that hangs up mid-conversation is a lane's impatience, not
// an error worth the stderr.
func serve(c net.Conn, f io.Writer, mu *sync.Mutex) error {
	fmt.Fprint(c, "220 sink ESMTP ready\n")
	s := bufio.NewScanner(c)
	s.Buffer(make([]byte, 64*1024), 1024*1024)
	inData := false
	var body strings.Builder
	for s.Scan() {
		line := s.Text()
		if inData {
			if line == "." {
				mu.Lock()
				fmt.Fprintf(f, "===== mail =====\n%s\n", body.String())
				mu.Unlock()
				body.Reset()
				inData = false
				fmt.Fprint(c, "250 accepted\n")
			} else {
				body.WriteString(line)
				body.WriteString("\n")
			}
			continue
		}
		cmd := strings.ToUpper(line)
		switch {
		case strings.HasPrefix(cmd, "EHLO"), strings.HasPrefix(cmd, "HELO"):
			// One 250 line, no extensions: internal/mail's
			// STARTTLS probe reads false and stays plain text.
			fmt.Fprint(c, "250 sink greets you\n")
		case strings.HasPrefix(cmd, "MAIL"), strings.HasPrefix(cmd, "RCPT"):
			fmt.Fprint(c, "250 ok\n")
		case cmd == "DATA":
			inData = true
			fmt.Fprint(c, "354 end with .\n")
		case cmd == "QUIT":
			fmt.Fprint(c, "221 bye\n")
			return nil
		case cmd == "RSET" || cmd == "NOOP":
			fmt.Fprint(c, "250 ok\n")
		default:
			fmt.Fprint(c, "250 ok\n")
		}
	}
	return s.Err()
}
