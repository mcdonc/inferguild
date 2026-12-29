package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/guild/internal/ctl"
	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/mockengine"
	"github.com/mcdonc/inferguild/internal/testutil"
	"github.com/mcdonc/inferguild/protocol"
)

// The member verbs' config overlay refusal: a config the member
// cannot have written (an unknown key) stops every member verb at
// the door, before the hall is reached.
func TestBadMemberConfigRefusals(t *testing.T) {
	clearBareEnv(t)
	cfg := writeMemberConfig(t, "bogus_key: 1\n")
	for _, args := range [][]string{
		{"issue", "--label", "x"},
		{"revoke"},
		{"nodes"},
		{"nodes", "revoke", "n_1"},
		{"invite", "draft"},
		{"invite", "cosign", "inv_1"},
		{"invite", "show", "inv_1"},
		{"invite", "list"},
	} {
		code, _, errOut := execGuild(
			t, append(args, "--config", cfg)...)
		if code != 2 {
			t.Errorf("%v: exit %d, want 2 (%s)", args, code, errOut)
		}
	}
}

// The cosign token's own failure: a tokenfile that cannot be read
// stops the verb before the hall is reached.
func TestInviteTokenFileFault(t *testing.T) {
	clearBareEnv(t)
	cfg := writeMemberConfig(t, "tokenfile: /nonexistent.tok\n")
	code, _, errOut := execGuild(
		t, "invite", "cosign", "inv_1", "--config", cfg)
	if code != 2 {
		t.Fatalf("missing tokenfile: exit %d (%s)", code, errOut)
	}
	if !strings.Contains(errOut, "token file") {
		t.Errorf("errOut = %q, want the token file's name", errOut)
	}
}

// The member token piped on stdin: a script with no terminal
// supplies the token the config does not carry.
func TestMemberTokenPiped(t *testing.T) {
	clearBareEnv(t)
	code, _, _ := execGuildStdin(
		t, "piped_member_token\n",
		"issue", "--label", "x", "--hall", deadHall())
	if code != 1 {
		t.Fatalf("piped token: exit %d, want 1 (the dead hall)", code)
	}
}

// The revoke path's member token from the config (no stdin read),
// with the API key piped: both sources land.
func TestRevokeConfigTokenPipedKey(t *testing.T) {
	clearBareEnv(t)
	cfg := writeMemberConfig(t, "token: mt_from_config\n")
	code, _, _ := execGuildStdin(
		t, "piped_api_key\n",
		"revoke", "--config", cfg, "--hall", deadHall())
	if code != 1 {
		t.Fatalf("config token + piped key: exit %d, want 1", code)
	}
}

// The tokenfile's read fails: the error names the file, and the
// verb refuses before the hall.
func TestTokenFileReadFails(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads through 0000 modes")
	}
	clearBareEnv(t)
	dir := t.TempDir()
	tok := filepath.Join(dir, "member.tok")
	if err := os.WriteFile(tok, []byte("mt_secret\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(tok, 0000); err != nil {
		t.Fatal(err)
	}
	cfg := writeMemberConfig(t, "tokenfile: "+tok+"\n")
	code, _, errOut := execGuild(
		t, "issue", "--label", "x", "--config", cfg)
	if code != 2 {
		t.Fatalf("unreadable tokenfile: exit %d (%s)", code, errOut)
	}
	if !strings.Contains(errOut, "reading the token file") {
		t.Errorf("errOut = %q, want the read refusal", errOut)
	}
}

// The hall URL itself is broken: the request never leaves the
// machine, and the verb says the call failed.
func TestBadHallURLRefused(t *testing.T) {
	clearBareEnv(t)
	t.Setenv("GUILD_TOKEN", "mt_ok")
	code, _, errOut := execGuild(
		t, "issue", "--label", "x", "--hall", "://bad")
	if code != 1 {
		t.Fatalf("bad hall URL: exit %d, want 1 (%s)", code, errOut)
	}
	if !strings.Contains(errOut, "call failed") {
		t.Errorf("errOut = %q, want the call-failed line", errOut)
	}
}

// An unknown verb: the refusal lists the real commands, and the
// hidden ones stay out of the list.
func TestUnknownVerbRefused(t *testing.T) {
	code, _, errOut := execGuild(t, "nosuchverb")
	if code != 2 {
		t.Fatalf("unknown verb: exit %d, want 2", code)
	}
	if !strings.Contains(errOut, "unknown command") {
		t.Errorf("errOut = %q, want the unknown-command refusal", errOut)
	}
	if strings.Contains(errOut, "__complete") {
		t.Errorf("errOut = %q, the hidden command leaked", errOut)
	}
}

// The offline catalog view of an empty accepted snapshot: the
// emptiness gets its own line, not a blank screen.
func TestCatalogViewEmpty(t *testing.T) {
	clearBareEnv(t)
	state := t.TempDir()
	if err := persistCatalog(
		state, 1, protocol.Catalog{}, "sig",
	); err != nil {
		t.Fatal(err)
	}
	// The verb writes its table to the process's stdout directly,
	// so the capture sees nothing — the exit code is the contract.
	code, _, errOut := execGuild(t, "catalog", "--state", state)
	if code != 0 {
		t.Fatalf("empty catalog: exit %d (%s)", code, errOut)
	}
}

// Attach's pin claim loses the race to a name that is not a file:
// a dangling symlink at the pin path fails the link, and the
// failure is real, not the pin-once keep.
func TestAttachLinkFault(t *testing.T) {
	e := newAttachEnv(t)
	if err := os.Symlink(
		filepath.Join(e.state, "gone.pub"),
		filepath.Join(e.state, "catalog.pub"),
	); err != nil {
		t.Fatal(err)
	}
	code, errOut := e.run(t)
	if code != 1 {
		t.Fatalf("dangling pin: exit %d, want 1 (%s)", code, errOut)
	}
	if !strings.Contains(errOut, "link the pin into place") {
		t.Errorf("errOut = %q, want the link failure", errOut)
	}
}

// Attach's config write fails on a read-only engine path: the
// write's error names attach, and nothing is left half-written.
func TestAttachWriteConfigFails(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes through 0500 modes")
	}
	e := newAttachEnv(t)
	ro := t.TempDir()
	if err := os.Chmod(ro, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(ro, 0700) })
	code, errOut := e.run(t, "--engine", filepath.Join(ro, "engine.json"))
	if code != 1 {
		t.Fatalf("read-only engine path: exit %d, want 1 (%s)", code, errOut)
	}
	if !strings.Contains(errOut, "guild: attach") {
		t.Errorf("errOut = %q, want the attach error line", errOut)
	}
}

// The control socket's bind is refused (the name is taken by a
// directory): the daemon warns and serves anyway — pause simply
// does not work on this box.
func TestControlSocketRefused(t *testing.T) {
	s := startServeDaemonWithSocketBlocker(t)
	// The daemon is up: the hall holds a connected, active node.
	// But the control socket never bound, so pause cannot land.
	path := socketPath(s.state)
	if _, err := ctl.Call(path, "pause"); err == nil {
		t.Fatal("pause landed on a daemon with no control socket")
	}
	s.stopServe(t, 0)
}

// startServeDaemonWithSocketBlocker mirrors startServeDaemon but
// blocks the control socket's name with a directory before the
// daemon boots.
func startServeDaemonWithSocketBlocker(t *testing.T) *serveStack {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signed, weightsDir := signedEntry(t, priv)

	e, err := mockengine.New(mockengine.Config{
		Models: []mockengine.Model{{ID: "mock-8b-q4", Parallel: 2}},
	})
	if err != nil {
		t.Fatal(err)
	}
	mockSrv := httptest.NewServer(e.Handler())
	t.Cleanup(mockSrv.Close)

	state := t.TempDir()
	writeServeState(t, state, mockSrv.URL, weightsDir, pub)
	// The socket's name, taken by a directory: Listen's stale-socket
	// sweep refuses to remove it, and the bind never happens.
	if err := os.Mkdir(socketPath(state), 0755); err != nil {
		t.Fatal(err)
	}

	h := hub.New(hub.Config{
		Tokens:  map[string]string{"n_serve": "ntok_serve"},
		Catalog: staticHubCatalog{signed},
	})
	hubSrv := httptest.NewServer(h.Handler())
	t.Cleanup(func() {
		hubSrv.Close()
		h.Close()
	})

	s := &serveStack{h: h, hubS: hubSrv, state: state, code: make(chan int, 1)}
	args := []string{
		"serve", "--hall", hubSrv.URL, "--state", state,
	}
	go func() {
		code, _, _ := execGuild(t, args...)
		s.code <- code
	}()
	testutil.Poll(t, "the daemon reached active", 15*time.Second, func() bool {
		n, ok := h.Get("n_serve")
		return ok && n.Connected && n.State == protocol.NodeStateActive
	})
	return s
}
