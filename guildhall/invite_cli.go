package main

// The members' invitation CLI (#117): draft, cosign, show, list —
// an HTTP client of the running guildhall, the "guildhall link
// approve" pattern. The member key authenticates every call (the
// Bearer the API gates on); it travels on the command line or in
// GUILDHALL_KEY and is never printed back. The founder reads the
// whole attestation chain with "invite list"; the sponsor reads a
// code back with "invite show" when the mail degraded to
// hand-delivery.

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

// inviteKey returns the call's credential: --key when given, else
// GUILDHALL_KEY. Neither means a refusal before any request — a
// keyless call would 401 anyway, and the message can say so
// sooner.
func inviteKey(explicit string) (string, bool) {
	if explicit != "" {
		return explicit, true
	}
	if env := os.Getenv("GUILDHALL_KEY"); env != "" {
		return env, true
	}
	return "", false
}

// invitePost is one authenticated POST with a JSON body.
func invitePost(
	addr, scheme, key, path string,
	body any,
) (int, []byte, error) {
	b, err := json.Marshal(body)
	if err != nil {
		return 0, nil, err
	}
	req, err := http.NewRequest(
		http.MethodPost, scheme+"://"+addr+path, strings.NewReader(string(b)),
	)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+key)
	return doInvite(req)
}

// inviteGet is one authenticated GET.
func inviteGet(
	addr, scheme, key, path string,
) (int, []byte, error) {
	req, err := http.NewRequest(
		http.MethodGet, scheme+"://"+addr+path, nil,
	)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	return doInvite(req)
}

// doInvite sends one request with the bounded client the approve
// CLI uses: a wedged guildhall fails the call in 10s, not never.
func doInvite(req *http.Request) (int, []byte, error) {
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, body, err
}

// runInvite implements "guildhall invite draft|cosign|show|list".
// Exit codes follow the house style: 2 for a bad invocation, 1 for
// a refused call, 0 for success (the attestation JSON on stdout).
func runInvite(args []string) int {
	if len(args) == 0 {
		usageInvite()
		return 2
	}
	switch args[0] {
	case "draft":
		return runInviteDraft(args[1:])
	case "cosign":
		return runInviteCosign(args[1:])
	case "show":
		return runInviteShow(args[1:])
	case "list":
		return runInviteList(args[1:])
	default:
		usageInvite()
		return 2
	}
}

func usageInvite() {
	fmt.Fprintln(os.Stderr, `usage: guildhall invite draft --to <email>`+
		` --name <invitee> --reason "<why>"
       guildhall invite cosign <id>
       guildhall invite show <id>
       guildhall invite list
flags: --addr host:port, --scheme http|https,
       --key <member key> (or $GUILDHALL_KEY)`)
}

// commonInviteFlags is the shared connection flags: the hall's
// address and scheme, and the member key.
func commonInviteFlags(fs *flag.FlagSet) (addr, scheme, key *string) {
	addr = fs.String("addr", "127.0.0.1:8080",
		"the running guildhall's address")
	scheme = fs.String("scheme", "http",
		"the guildhall's scheme (https when it serves TLS)")
	key = fs.String("key", "",
		"the member key (default: $GUILDHALL_KEY)")
	return addr, scheme, key
}

// credential resolves the shared flags into a usable credential or
// an exit-2 refusal with the message.
func credential(
	key string,
	fs *flag.FlagSet,
) (string, int) {
	k, ok := inviteKey(key)
	if !ok {
		fmt.Fprintln(os.Stderr,
			"guildhall: no member key — pass --key or set GUILDHALL_KEY")
		return "", 2
	}
	return k, 0
}

// runInviteDraft posts the draft: the invitee identity, the mailbox
// the attestation carries, the reason both audiences read.
func runInviteDraft(args []string) int {
	fs := flag.NewFlagSet("guildhall invite draft", flag.ContinueOnError)
	addr, scheme, key := commonInviteFlags(fs)
	to := fs.String("to", "",
		"the invitee's email — the mailbox the attestation carries "+
			"(required)")
	name := fs.String("name", "",
		"the invitee's display name (required)")
	reason := fs.String("reason", "",
		"one line the invitee and the founder will both read (required)")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: guildhall invite draft --to <email>"+
			" --name <invitee> --reason \"<why>\"")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *to == "" || *name == "" || *reason == "" {
		fs.Usage()
		return 2
	}
	k, code := credential(*key, fs)
	if code != 0 {
		return code
	}
	status, body, err := invitePost(*addr, *scheme, k, "/invitations",
		map[string]string{
			"invitee": *name, "email": *to, "reason": *reason,
		})
	if err != nil {
		fmt.Fprintf(os.Stderr, "guildhall: draft: %v\n", err)
		return 1
	}
	return printAttestation(status, body)
}

// runInviteCosign posts the second signature. When this call
// completes the attestation, the mint and the mail happen
// server-side; the reply carries the code.
func runInviteCosign(args []string) int {
	fs := flag.NewFlagSet("guildhall invite cosign", flag.ContinueOnError)
	addr, scheme, key := commonInviteFlags(fs)
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: guildhall invite cosign <id>")
		fs.PrintDefaults()
	}
	rest := args
	var id string
	if len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
		id, rest = rest[0], rest[1:]
	}
	if err := fs.Parse(rest); err != nil {
		return 2
	}
	if id == "" && fs.NArg() == 1 {
		id = fs.Arg(0)
	}
	if id == "" {
		fs.Usage()
		return 2
	}
	k, code := credential(*key, fs)
	if code != 0 {
		return code
	}
	status, body, err := invitePost(
		*addr, *scheme, k, "/invitations/"+id+"/cosign",
		map[string]string{},
	)
	if err != nil {
		fmt.Fprintf(os.Stderr, "guildhall: cosign %s: %v\n", id, err)
		return 1
	}
	return printAttestation(status, body)
}

// runInviteShow reads one attestation back — the sponsor's tool
// when the mail degraded to hand-delivery: the code is in the
// reply.
func runInviteShow(args []string) int {
	fs := flag.NewFlagSet("guildhall invite show", flag.ContinueOnError)
	addr, scheme, key := commonInviteFlags(fs)
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: guildhall invite show <id>")
		fs.PrintDefaults()
	}
	rest := args
	var id string
	if len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
		id, rest = rest[0], rest[1:]
	}
	if err := fs.Parse(rest); err != nil {
		return 2
	}
	if id == "" && fs.NArg() == 1 {
		id = fs.Arg(0)
	}
	if id == "" {
		fs.Usage()
		return 2
	}
	k, code := credential(*key, fs)
	if code != 0 {
		return code
	}
	status, body, err := inviteGet(*addr, *scheme, k, "/invitations/"+id)
	if err != nil {
		fmt.Fprintf(os.Stderr, "guildhall: show %s: %v\n", id, err)
		return 1
	}
	return printAttestation(status, body)
}

// runInviteList reads the member's (or, for the founder, the whole
// guild's) attestation chain.
func runInviteList(args []string) int {
	fs := flag.NewFlagSet("guildhall invite list", flag.ContinueOnError)
	addr, scheme, key := commonInviteFlags(fs)
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: guildhall invite list")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	k, code := credential(*key, fs)
	if code != 0 {
		return code
	}
	status, body, err := inviteGet(*addr, *scheme, k, "/invitations")
	if err != nil {
		fmt.Fprintf(os.Stderr, "guildhall: list: %v\n", err)
		return 1
	}
	return printAttestation(status, body)
}

// printAttestation is the subcommands' shared output: the JSON on
// stdout, the refusal's sentence on stderr with its status.
func printAttestation(status int, body []byte) int {
	if status != http.StatusOK && status != http.StatusCreated {
		fmt.Fprintf(os.Stderr, "guildhall: refused: %s: %s\n",
			http.StatusText(status), strings.TrimSpace(string(body)))
		return 1
	}
	fmt.Println(string(body))
	return 0
}
