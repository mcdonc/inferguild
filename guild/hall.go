// The member verbs' shared plumbing (issue #157): how `guild` finds
// the hall, and how it holds the member key.
//
// The hall's base URL is the -hall flag, else $GUILD_HALL, else the
// dev hall at 127.0.0.1:8080.
//
// The member key's discipline is the acceptance criterion's core:
// no verb accepts it on the command line — argv is visible to every
// other process on the machine and lives in shell history. The key
// comes from $GUILD_KEY, from stdin when stdin is piped (the agent
// recipe's path), or from a masked prompt on the terminal (the
// member typing it per act). It is never logged, never written to a
// store, never echoed into an error message: the only place a key
// or a freshly minted secret travels is stdout, once — the reply
// that carries it.

package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"golang.org/x/term"
)

// defaultHall is the dev hall; a member points -hall at their guild
// for anything real.
const defaultHall = "http://127.0.0.1:8080"

// hallTimeout bounds one call: a wedged hall fails the verb in 15s,
// not never. Generous next to the control clients' 10s — the tab
// pulls a real record.
const hallTimeout = 15 * time.Second

// memberFlagSet is a member verb's flag set: the shared -hall flag,
// errors and usage on stderr, the verb name on every refusal.
// memberId names the verb for the usage line ("guild link approve").
func memberFlagSet(memberId string) (*flag.FlagSet, *string) {
	fs := flag.NewFlagSet("guild "+memberId, flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	hall := fs.String("hall", os.Getenv("GUILD_HALL"),
		"the guildhall's base URL (default: $GUILD_HALL or "+defaultHall+")")
	return fs, hall
}

// hallOf resolves the base URL: the flag (which already carries the
// env default), else the dev default. Trailing slashes go.
func hallOf(hall string) string {
	if hall == "" {
		hall = defaultHall
	}
	return strings.TrimRight(hall, "/")
}

// memberKey resolves the act's credential, in the order the docs
// promise: $GUILD_KEY, then piped stdin, then the masked prompt on
// the terminal. Stdin that is not a terminal is read as the piped
// path — a pipe, or a redirected file, one line. The key returns
// trimmed; empty is an error.
func memberKey() (string, error) {
	if env := os.Getenv("GUILD_KEY"); env != "" {
		return strings.TrimSpace(env), nil
	}
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		b, rerr := io.ReadAll(io.LimitReader(os.Stdin, 4<<10))
		if rerr == nil {
			if k := strings.TrimSpace(string(b)); k != "" {
				return k, nil
			}
		}
		// Stdin piped empty, redirected empty, or closed: fall to
		// the terminal, and refuse honestly when there is none —
		// a script with no tty wants the refusal, not a hang.
	}
	return promptKey()
}

// promptKey reads the key from the terminal with echo off — the
// typed-per-act path. Stdin piped never reaches here (memberKey
// answers it first); a stdin that is not a terminal is read as a
// plain line, the redirected-file case, and echo cannot be on for
// a file anyway.
func promptKey() (string, error) {
	if term.IsTerminal(int(os.Stdin.Fd())) {
		fmt.Fprint(os.Stderr, "member key: ")
		b, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Fprintln(os.Stderr)
		if err != nil {
			return "", fmt.Errorf("read the key: %w", err)
		}
		k := strings.TrimSpace(string(b))
		if k == "" {
			return "", fmt.Errorf("no key typed")
		}
		return k, nil
	}
	// Not a terminal and not piped input: the verb ran with stdin
	// closed or attached to something odd. Ask for one line anyway
	// — /dev/tty first, the honest refusal when there is none.
	tty, err := os.Open("/dev/tty")
	if err != nil {
		return "", fmt.Errorf(
			"no key: set $GUILD_KEY, pipe it on stdin, or run the verb "+
				"at a terminal: %w", err,
		)
	}
	defer tty.Close()
	fmt.Fprint(os.Stderr, "member key: ")
	line, err := bufio.NewReader(tty).ReadString('\n')
	fmt.Fprintln(os.Stderr)
	if err != nil && line == "" {
		return "", fmt.Errorf("read the key: %w", err)
	}
	k := strings.TrimSpace(line)
	if k == "" {
		return "", fmt.Errorf("no key typed")
	}
	return k, nil
}

// memberKeyNoStdin resolves the act's member key without touching
// stdin: $GUILD_KEY, else the masked prompt. The verbs whose stdin
// carries another secret (the serving token a revoke kills) use
// this, so the two channels never swap cargoes.
func memberKeyNoStdin() (string, error) {
	if env := os.Getenv("GUILD_KEY"); env != "" {
		return strings.TrimSpace(env), nil
	}
	return promptKey()
}

// promptSecret reads one named secret from the terminal (masked on
// a tty) or from piped stdin — the shape memberKey gives the member
// key, generalized for the verbs whose stdin carries a different
// secret. prompt is the label ("serving token").
func promptSecret(prompt string) (string, error) {
	if term.IsTerminal(int(os.Stdin.Fd())) {
		fmt.Fprintf(os.Stderr, "%s: ", prompt)
		b, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Fprintln(os.Stderr)
		if err != nil {
			return "", fmt.Errorf("read the %s: %w", prompt, err)
		}
		k := strings.TrimSpace(string(b))
		if k == "" {
			return "", fmt.Errorf("no %s typed", prompt)
		}
		return k, nil
	}
	b, rerr := io.ReadAll(io.LimitReader(os.Stdin, 4<<10))
	if rerr == nil {
		if k := strings.TrimSpace(string(b)); k != "" {
			return k, nil
		}
	}
	tty, err := os.Open("/dev/tty")
	if err != nil {
		return "", fmt.Errorf(
			"no %s: pipe it on stdin or run the verb at a terminal: %w",
			prompt, err,
		)
	}
	defer tty.Close()
	fmt.Fprintf(os.Stderr, "%s: ", prompt)
	line, lerr := bufio.NewReader(tty).ReadString('\n')
	fmt.Fprintln(os.Stderr)
	if lerr != nil && line == "" {
		return "", fmt.Errorf("read the %s: %w", prompt, lerr)
	}
	k := strings.TrimSpace(line)
	if k == "" {
		return "", fmt.Errorf("no %s typed", prompt)
	}
	return k, nil
}

// memberCall is one authenticated hall call: the method, the path,
// the bearer key, and an optional JSON body. The reply's body
// returns raw — each verb renders its own answer. The key goes in
// the Authorization header and nowhere else; errors quote status
// and body, never the credential.
func memberCall(
	method, base, path, key string, body any,
) (int, []byte, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		rd = strings.NewReader(string(b))
	}
	req, err := http.NewRequest(method, base+path, rd)
	if err != nil {
		return 0, nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", "Bearer "+key)
	client := &http.Client{Timeout: hallTimeout}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	return resp.StatusCode, b, err
}

// refused renders a refused call: status and the hall's sentence.
// Exit 1, the house style's operational failure.
func refused(verb string, status int, body []byte) int {
	fmt.Fprintf(os.Stderr, "guild: %s refused: %s: %s\n",
		verb, http.StatusText(status), strings.TrimSpace(string(body)))
	return 1
}

// callFailed renders a call that never reached the hall.
func callFailed(verb string, err error) int {
	fmt.Fprintf(os.Stderr, "guild: %s: %v\n", verb, err)
	return 1
}
