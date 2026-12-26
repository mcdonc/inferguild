// The member verbs' shared plumbing (issue #157): how `guild` finds
// the hall, and how it holds the member token.
//
// The hall's base URL is the --hall flag, else $GUILD_HALL, else the
// dev hall at the default address (internal/halladdr, #194).
//
// The member token's discipline is the acceptance criterion's core:
// no verb accepts it on the command line — argv is visible to every
// other process on the machine and lives in shell history. The key
// comes from $GUILD_TOKEN, from the config file's token (#330, the
// key itself) or its tokenfile (#226, a path to a file holding the
// key), from stdin when stdin is piped (the agent recipe's path), or
// from a masked prompt on the terminal (the member typing it per
// act). It is never logged, never echoed into an error message, never
// written by the tool: the only place a key or a freshly minted
// secret travels is stdout, once — the reply that carries it. A
// config may carry the key inline (#330); such a file belongs at mode
// 600, and the loader warns when it reads one that is not owner-only.

package main

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/mcdonc/inferguild/internal/halladdr"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

// defaultHall is the dev hall; a member points --hall at their guild
// for anything real. The number lives in internal/halladdr (#194).
var defaultHall = halladdr.Base()

// hallTimeout bounds one call: a wedged hall fails the verb in 15s,
// not never. Generous next to the control clients' 10s — the tab
// pulls a real record.
const hallTimeout = 15 * time.Second

// addMemberFlags declares the two flags every member verb takes:
// the shared --hall flag and the --config flag of the member config
// file (#226). The member token itself never rides the command line
// — it comes from $GUILD_TOKEN, the config's token or tokenfile,
// piped stdin, or the prompt (memberToken below).
func addMemberFlags(cmd *cobra.Command) {
	cmd.Flags().String("hall", os.Getenv("GUILD_HALL"),
		"the guildhall's base URL (default: $GUILD_HALL or "+defaultHall+")")
	cmd.Flags().String("config", "",
		"path to the member config file (#226): its hall fills --hall "+
			"when the command line left it alone, and its token or "+
			"tokenfile supplies the member token; default "+
			"$XDG_CONFIG_HOME/guild/config.yaml, else "+
			"~/.config/guild/config.yaml")
}

// hallOf resolves the base URL: the flag (which already carries the
// env default), else the dev default. Trailing slashes go.
func hallOf(hall string) string {
	if hall == "" {
		hall = defaultHall
	}
	return strings.TrimRight(hall, "/")
}

// memberToken resolves the act's credential, in the order the docs
// promise: $GUILD_TOKEN, then the config's inline token (#330), then
// its tokenfile (#226), then piped stdin, then the masked prompt on
// the terminal. Stdin that is not a terminal is read as the piped
// path — a pipe, or a redirected file, one line. The key returns
// trimmed; a blank env or inline token is unset and the next road
// answers — a blank tokenfile refuses (readMemberTokenFile).
func memberToken(cfg *memberConfig) (string, error) {
	if env := strings.TrimSpace(os.Getenv("GUILD_TOKEN")); env != "" {
		return env, nil
	}
	if cfg != nil {
		if cfg.token != "" {
			return strings.TrimSpace(cfg.token), nil
		}
		if cfg.tokenfile != "" {
			return readMemberTokenFile(cfg.tokenfile)
		}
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

// readMemberTokenFile reads the member token from the file tokenfile
// names — the tokenfile step of #226. The file holds the key and
// nothing else; the read carries the stdin path's 4KB cap, and an
// unreadable or empty file refuses, the same rule the pi extension's
// tokenFile holds. The key never appears in the error.
func readMemberTokenFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("reading the token file %s: %w", path, err)
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 4<<10))
	if err != nil {
		return "", fmt.Errorf("reading the token file %s: %w", path, err)
	}
	tok := strings.TrimSpace(string(b))
	if tok == "" {
		return "", fmt.Errorf("the token file %s is empty", path)
	}
	return tok, nil
}

// promptMemberToken reads the member token from the terminal with
// echo off — the
// typed-per-act path. Stdin piped never reaches here (memberToken
// answers it first); a stdin that is not a terminal is read as a
// plain line, the redirected-file case, and echo cannot be on for
// a file anyway.
func promptKey() (string, error) {
	if term.IsTerminal(int(os.Stdin.Fd())) {
		return readSecret(os.Stdin, "member token")
	}
	// Not a terminal and not piped input: the verb ran with stdin
	// closed or attached to something odd. Ask on /dev/tty — the
	// masked read, so the token never echoes — and refuse honestly
	// when there is none.
	tty, err := os.Open("/dev/tty")
	if err != nil {
		return "", fmt.Errorf(
			"no member token: set $GUILD_TOKEN, name the token or a "+
				"tokenfile in the config, pipe it on stdin, or run the "+
				"verb at a terminal: %w", err,
		)
	}
	defer tty.Close()
	return readSecret(tty, "member token")
}

// memberTokenNoStdin resolves the act's member token without touching
// stdin: $GUILD_TOKEN, else the config's inline token (#330), else
// its tokenfile (#226), else the masked prompt. A blank $GUILD_TOKEN
// is unset, the next road answers. The verbs whose stdin carries
// another secret (the API key a revoke kills) use this, so the two
// channels never swap cargoes.
func memberTokenNoStdin(cfg *memberConfig) (string, error) {
	if env := strings.TrimSpace(os.Getenv("GUILD_TOKEN")); env != "" {
		return env, nil
	}
	if cfg != nil {
		if cfg.token != "" {
			return strings.TrimSpace(cfg.token), nil
		}
		if cfg.tokenfile != "" {
			return readMemberTokenFile(cfg.tokenfile)
		}
	}
	return promptKey()
}

// promptSecret reads one named secret from the terminal (masked on
// a tty) or from piped stdin — the shape memberToken gives the member
// key, generalized for the verbs whose stdin carries a different
// secret. prompt is the label ("API key").
func promptSecret(prompt string) (string, error) {
	if term.IsTerminal(int(os.Stdin.Fd())) {
		return readSecret(os.Stdin, prompt)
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
	return readSecret(tty, prompt)
}

// readSecret prompts on f and reads one line with echo off — the
// masked read for every terminal path, whichever fd the terminal
// arrived on. A secret a bystander can read off the screen is not
// a masked prompt, so there is no plain-line fallback here.
func readSecret(f *os.File, prompt string) (string, error) {
	fmt.Fprintf(os.Stderr, "%s: ", prompt)
	b, err := term.ReadPassword(int(f.Fd()))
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
func refused(
	log *slog.Logger, verb string, status int, body []byte,
) int {
	log.Error("guild: the call was refused",
		"verb", verb, "status", http.StatusText(status),
		"body", strings.TrimSpace(string(body)))
	return 1
}

// callFailed renders a call that never reached the hall.
func callFailed(log *slog.Logger, verb string, err error) int {
	log.Error("guild: the call failed", "verb", verb, "err", err)
	return 1
}

// plainStderr writes lines to stderr as plain text: no timestamps,
// no level fields. Each line wraps at 80 columns where the words
// allow: the first line carries the "guild: " prefix, continuation
// lines indent by two spaces, and words stay whole, so a path or a
// command survives on one line. A single word wider than the width
// stands on its own line rather than splitting. The emitter reflows
// whitespace, so notes carry plain prose only. The member verbs
// speak to the member at a terminal, not to a log collector (#356).
func plainStderr(lines ...string) {
	const width = 80
	for _, line := range lines {
		words := strings.Fields(line)
		if len(words) == 0 {
			continue
		}
		cur := "guild: " + words[0]
		for _, w := range words[1:] {
			if len(cur)+1+len(w) > width {
				fmt.Fprintln(os.Stderr, cur)
				cur = "  " + w
				continue
			}
			cur += " " + w
		}
		fmt.Fprintln(os.Stderr, cur)
	}
}

// memberGet is the read member verbs' shared skeleton: the member
// config, the argv refusal, the token, and one authenticated GET.
// The hall's answer hands to render, which unmarshals and draws it;
// --json short-circuits with the verbatim answer for scripts. The
// verb's name comes from the command, for the flag's story and
// every error.
//
// The argv refusal carries the house rule (#157): argv is visible
// to every process on the machine, so no member verb takes a secret
// there. The refusal names the rule, so a member who pasted a key
// learns the habit.
func memberGet(
	log *slog.Logger, cmd *cobra.Command, args []string,
	path string, render func([]byte) int,
) int {
	cfg, cfgCode := applyMemberConfig(log, cmd)
	if cfgCode != 0 {
		return cfgCode
	}
	if len(args) > 0 {
		log.Error("guild: the verb takes no arguments — the member "+
			"token never rides argv; set GUILD_TOKEN, name the token or "+
			"a tokenfile in the config, pipe it, or type it",
			"verb", cmd.Name())
		return 2
	}
	hall, _ := cmd.Flags().GetString("hall")
	asJSON, _ := cmd.Flags().GetBool("json")
	tok, err := memberToken(cfg)
	if err != nil {
		log.Error("guild: the member token", "verb", cmd.Name(), "err", err)
		return 2
	}
	status, body, err := memberCall(
		"GET", hallOf(hall), path, tok, nil,
	)
	if err != nil {
		return callFailed(log, cmd.Name(), err)
	}
	if status != http.StatusOK {
		return refused(log, cmd.Name(), status, body)
	}
	if asJSON {
		fmt.Println(strings.TrimSpace(string(body)))
		return 0
	}
	return render(body)
}
