package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mcdonc/inferguild/protocol"
	"github.com/spf13/cobra"
)

// execGuildStdin runs the CLI with os.Stdin replaced by a pipe the
// test feeds: the token-prompt arms read the piped bytes instead of
// the harness's stdin. Restored before the verb's output is read.
func execGuildStdin(
	t *testing.T, stdin string, args ...string,
) (code int, out, errOut string) {
	t.Helper()
	oldIn := os.Stdin
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdin = r
	go func() {
		_, _ = io.WriteString(w, stdin)
		_ = w.Close()
	}()
	t.Cleanup(func() {
		os.Stdin = oldIn
		_ = r.Close()
		_ = w.Close()
	})
	code, out, errOut = execGuild(t, args...)
	os.Stdin = oldIn
	return code, out, errOut
}

// stubHall mints a one-route hall answering a fixed body and status,
// for the member verbs' reply arms.
func stubHall(t *testing.T, reply string, status int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(reply))
		}))
	t.Cleanup(srv.Close)
	return srv
}

func deadHall() string {
	srv := httptest.NewServer(http.HandlerFunc(func(
		w http.ResponseWriter, r *http.Request) {
	}))
	url := srv.URL
	srv.Close()
	return url
}

func clearBareEnv(t *testing.T) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("GUILD_TOKEN", "")
	t.Setenv("GUILD_HALL", "")
}

func TestAddressFaults(t *testing.T) {
	clearBareEnv(t)
	// No target: a usage error, not a call.
	if code, _, _ := execGuild(t, "address", "set"); code != 2 {
		t.Fatalf("no target: exit %d, want 2", code)
	}
	if code, _, _ := execGuild(t, "address", "set", "a", "b"); code != 2 {
		t.Fatalf("two targets: exit %d, want 2", code)
	}
	// A broken member config refuses before the call.
	cfg := writeMemberConfig(t, "bogus_key: 1\n")
	if code, _, errOut := execGuild(
		t, "address", "set", "10.0.0.1", "--config", cfg); code != 2 {
		t.Fatalf("bogus config: exit %d (%s)", code, errOut)
	}
	// A tokenfile the hall never hears about.
	cfg = writeMemberConfig(t, "tokenfile: /nonexistent.tok\n")
	if code, _, _ := execGuild(
		t, "address", "set", "10.0.0.1", "--config", cfg); code != 2 {
		t.Fatalf("missing tokenfile: exit %d, want 2", code)
	}
	// The hall is unreachable.
	t.Setenv("GUILD_TOKEN", "mt_ok")
	if code, _, errOut := execGuild(t, "address", "set", "10.0.0.1",
		"--hall", deadHall()); code != 1 {
		t.Fatalf("unreachable hall: exit %d, want 1 (%s)", code, errOut)
	}
	// The hall refuses the change.
	st := stubHall(t, "no", http.StatusForbidden)
	t.Setenv("GUILD_TOKEN", "mt_ok")
	if code, _, _ := execGuild(t, "address", "set", "10.0.0.1",
		"--hall", st.URL); code != 1 {
		t.Fatalf("refused address: exit %d, want 1", code)
	}
	// The healthy call records the address.
	st = stubHall(t, "{}", http.StatusOK)
	if code, out, _ := execGuild(t, "address", "set", "10.0.0.1",
		"--hall", st.URL); code != 0 || !strings.Contains(
		out, "10.0.0.1") {
		t.Fatalf("healthy address: exit %d out %q", code, out)
	}
}

func TestIssueFaults(t *testing.T) {
	clearBareEnv(t)
	t.Setenv("GUILD_TOKEN", "mt_ok")
	if code, _, _ := execGuild(t, "issue"); code != 2 {
		t.Fatalf("no label: exit %d, want 2", code)
	}
	if code, _, _ := execGuild(t, "issue", "--label", "x",
		"stray-arg"); code != 2 {
		t.Fatalf("stray arg: exit %d, want 2", code)
	}
	t.Setenv("GUILD_TOKEN", "")
	cfg := writeMemberConfig(t, "tokenfile: /nonexistent.tok\n")
	if code, _, _ := execGuild(
		t, "issue", "--label", "x", "--config", cfg); code != 2 {
		t.Fatalf("missing tokenfile: exit %d, want 2", code)
	}
	t.Setenv("GUILD_TOKEN", "mt_ok")
	if code, _, _ := execGuild(t, "issue", "--label", "x",
		"--hall", deadHall()); code != 1 {
		t.Fatalf("unreachable hall: exit %d, want 1", code)
	}
	st := stubHall(t, "no", http.StatusForbidden)
	if code, _, _ := execGuild(t, "issue", "--label", "x",
		"--hall", st.URL); code != 1 {
		t.Fatalf("refused issue: exit %d, want 1", code)
	}
	st = stubHall(t, "not json", http.StatusCreated)
	if code, _, _ := execGuild(t, "issue", "--label", "x",
		"--hall", st.URL); code != 1 {
		t.Fatalf("corrupt mint: exit %d, want 1", code)
	}
}

func TestRevokeFaults(t *testing.T) {
	clearBareEnv(t)
	t.Setenv("GUILD_TOKEN", "mt_ok")
	// The founder's pair refuses the wrong shapes.
	if code, _, _ := execGuild(t, "revoke", "a", "b", "c"); code != 2 {
		t.Fatalf("three args: exit %d, want 2", code)
	}
	if code, _, _ := execGuild(t, "revoke", "alice"); code != 2 {
		t.Fatalf("member without label: exit %d, want 2", code)
	}
	// The labeled revoke's fault arms.
	t.Setenv("GUILD_TOKEN", "")
	cfg := writeMemberConfig(t, "tokenfile: /nonexistent.tok\n")
	if code, _, _ := execGuild(
		t, "revoke", "alice", "laptop", "--config", cfg); code != 2 {
		t.Fatalf("missing tokenfile: exit %d, want 2", code)
	}
	t.Setenv("GUILD_TOKEN", "mt_ok")
	if code, _, _ := execGuild(t, "revoke", "alice", "laptop",
		"--hall", deadHall()); code != 1 {
		t.Fatalf("unreachable hall: exit %d, want 1", code)
	}
	st := stubHall(t, "no", http.StatusForbidden)
	if code, _, _ := execGuild(t, "revoke", "alice", "laptop",
		"--hall", st.URL); code != 1 {
		t.Fatalf("refused revoke: exit %d, want 1", code)
	}
	st = stubHall(t, "not json", http.StatusOK)
	if code, _, _ := execGuild(t, "revoke", "alice", "laptop",
		"--hall", st.URL); code != 1 {
		t.Fatalf("corrupt revoke: exit %d, want 1", code)
	}
}

func TestRevokeOwnPipedKey(t *testing.T) {
	clearBareEnv(t)
	t.Setenv("GUILD_TOKEN", "mt_ok")
	st := stubHall(t, "{}", http.StatusOK)
	code, _, errOut := execGuildStdin(t, "apikey123\n",
		"revoke", "--hall", st.URL)
	if code != 0 {
		t.Fatalf("own revoke: exit %d (%s)", code, errOut)
	}
	st = stubHall(t, "no", http.StatusForbidden)
	if code, _, _ := execGuildStdin(t, "apikey123\n",
		"revoke", "--hall", st.URL); code != 1 {
		t.Fatalf("refused own revoke: exit %d, want 1", code)
	}
	if code, _, _ := execGuildStdin(t, "apikey123\n",
		"revoke", "--hall", deadHall()); code != 1 {
		t.Fatalf("unreachable own revoke: exit %d, want 1", code)
	}
	// The token itself is missing: the verb refuses before the key.
	t.Setenv("GUILD_TOKEN", "")
	cfg := writeMemberConfig(t, "tokenfile: /nonexistent.tok\n")
	if code, _, _ := execGuildStdin(t, "apikey123\n",
		"revoke", "--config", cfg); code != 2 {
		t.Fatalf("missing tokenfile: exit %d, want 2", code)
	}
}

func TestTabAndNodesFaults(t *testing.T) {
	clearBareEnv(t)
	// A stray argument is refused: the token never rides argv.
	if code, _, _ := execGuild(t, "tab", "stray"); code != 2 {
		t.Fatalf("tab stray arg: exit %d, want 2", code)
	}
	// The token is missing.
	cfg := writeMemberConfig(t, "tokenfile: /nonexistent.tok\n")
	if code, _, _ := execGuild(
		t, "tab", "--config", cfg); code != 2 {
		t.Fatalf("tab missing tokenfile: exit %d, want 2", code)
	}
	t.Setenv("GUILD_TOKEN", "mt_ok")
	if code, _, _ := execGuild(t, "tab",
		"--hall", deadHall()); code != 1 {
		t.Fatalf("tab unreachable: exit %d, want 1", code)
	}
	st := stubHall(t, "no", http.StatusForbidden)
	if code, _, _ := execGuild(t, "tab",
		"--hall", st.URL); code != 1 {
		t.Fatalf("tab refused: exit %d, want 1", code)
	}
	// The tab body is not a tab.
	st = stubHall(t, "not json", http.StatusOK)
	if code, _, _ := execGuild(t, "tab",
		"--hall", st.URL); code != 1 {
		t.Fatalf("corrupt tab: exit %d, want 1", code)
	}
	// The nodes list is corrupt.
	st = stubHall(t, "not json", http.StatusOK)
	if code, _, _ := execGuild(t, "nodes",
		"--hall", st.URL); code != 1 {
		t.Fatalf("corrupt nodes: exit %d, want 1", code)
	}
	// nodes revoke's fault arms.
	if code, _, _ := execGuild(t, "nodes", "revoke"); code != 2 {
		t.Fatalf("nodes revoke no id: exit %d, want 2", code)
	}
	t.Setenv("GUILD_TOKEN", "")
	if code, _, _ := execGuild(
		t, "nodes", "revoke", "n_x", "--config", cfg); code != 2 {
		t.Fatalf("nodes revoke missing tokenfile: exit %d, want 2",
			code)
	}
	t.Setenv("GUILD_TOKEN", "mt_ok")
	if code, _, _ := execGuild(t, "nodes", "revoke", "n_x",
		"--hall", deadHall()); code != 1 {
		t.Fatalf("nodes revoke unreachable: exit %d, want 1", code)
	}
}

// printTab's optional-field arms: an entry with a note, a voided
// entry, a proposal with a decision and a reason, and the events
// list.
func TestPrintTabFullShape(t *testing.T) {
	clearBareEnv(t)
	t.Setenv("GUILD_TOKEN", "mt_ok")
	st := stubHall(t, `{
  "member": "ada", "balance": 5, "floor": -100, "earnings": 7,
  "address": "10.0.0.9",
  "entries": [
    {"id": 1, "debit": "ada", "credit": "hall", "groats": 3,
     "kind": "topup", "note": "seed", "voided": true},
    {"id": 2, "debit": "ada", "credit": "hall", "groats": 2,
     "kind": "topup", "voided": false}
  ],
  "proposals": [
    {"id": 1, "model": "mock-8b-q4", "status": "approved",
     "reason": "the bench holds", "proposed_at": "t1",
     "decided_at": "t2"}
  ],
  "events": [
    {"ts": "t1", "kind": "member.joined", "detail": "ada"}
  ]
}`, http.StatusOK)
	code, out, _ := execGuild(t, "tab", "--hall", st.URL)
	if code != 0 {
		t.Fatalf("full tab: exit %d", code)
	}
	for _, want := range []string{
		"address:  10.0.0.9", "(voided)", "note: seed",
		"decided t2", "why: the bench holds", "member.joined",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("full tab: %q missing from %q", want, out)
		}
	}
}

func TestFleetPrintByModelArms(t *testing.T) {
	clearFleetEnv(t)
	// An unnamed member serves a catalog model.
	st := newFleetStub(t, `{
		"nodes": [
			{"id":"n1","member":"","connected":true,
			 "state":"active","models":[{"id":"m1","slots_free":1}]}
		],
		"catalog": ["m1"]
	}`, 0)
	code, out, _ := execGuild(t, "fleet", "--by-model", "--hall", st.srv.URL)
	if code != 0 {
		t.Fatalf("fleet by model: exit %d", code)
	}
	for _, want := range []string{
		"  -  active  (1 slots free)",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("fleet arms: %q missing from %q", want, out)
		}
	}
	// The catalog empty: the advertised list is the spine.
	st = newFleetStub(t, `{
		"nodes": [
			{"id":"n1","member":"ada","connected":true,
			 "state":"active","models":[{"id":"m1","slots_free":1}]}
		],
		"catalog": []
	}`, 0)
	code, out, _ = execGuild(t, "fleet", "--by-model", "--hall", st.srv.URL)
	if code != 0 || !strings.Contains(out, "the catalog is empty") {
		t.Fatalf("empty catalog: exit %d out %q", code, out)
	}
	// An advertiser whose model the catalog does not carry.
	st = newFleetStub(t, `{
		"nodes": [
			{"id":"n1","member":"","connected":true,
			 "state":"active","models":[{"id":"m1","slots_free":1}]}
		],
		"catalog": ["m2"]
	}`, 0)
	code, out, _ = execGuild(t, "fleet", "--by-model", "--hall", st.srv.URL)
	if code != 0 || !strings.Contains(
		out, "also advertised, not in the catalog: m1") {
		t.Fatalf("extra advertised: exit %d out %q", code, out)
	}
	// Nothing at all: the honest empty line.
	st = newFleetStub(t, `{"nodes":[],"catalog":[]}`, 0)
	code, out, _ = execGuild(t, "fleet", "--by-model", "--hall", st.srv.URL)
	if code != 0 || !strings.Contains(out, "no nodes and no catalog") {
		t.Fatalf("empty fleet: exit %d out %q", code, out)
	}
	// A catalog model nobody serves.
	st = newFleetStub(t, `{
		"nodes": [], "catalog": ["m1"]
	}`, 0)
	code, out, _ = execGuild(t, "fleet", "--by-model", "--hall", st.srv.URL)
	if code != 0 || !strings.Contains(out, "(no node advertises this)") {
		t.Fatalf("unserved model: exit %d out %q", code, out)
	}
}

func TestResolveIdentityFaults(t *testing.T) {
	// A state dir that is a file.
	f := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(f, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveIdentity(f); err == nil ||
		!strings.Contains(err.Error(), "not a directory") {
		t.Fatalf("file state dir: %v", err)
	}
	// A state dir the daemon cannot write into.
	dir := t.TempDir()
	if err := os.Chmod(dir, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0700) })
	if _, err := resolveIdentity(dir); err == nil ||
		!strings.Contains(err.Error(), "state dir") {
		t.Fatalf("read-only state dir: %v", err)
	}
	// A stat error that is not "missing".
	dir = t.TempDir()
	f = filepath.Join(dir, "node.json")
	if err := os.WriteFile(f, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0000); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0500); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveIdentity(dir); err == nil ||
		!strings.Contains(err.Error(), "state dir") {
		t.Fatalf("unwritable state dir: %v", err)
	}
}

func TestResolveIdentityPermissionRefusal(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads through 0000 modes")
	}
	dir := t.TempDir()
	f := filepath.Join(dir, "node.json")
	if err := os.WriteFile(f, []byte("x"), 0400); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(f, 0000); err != nil {
		t.Fatal(err)
	}
	_, err := resolveIdentity(dir)
	if err == nil || !strings.Contains(
		err.Error(), "node.json must") {
		t.Fatalf("unreadable node.json: %v", err)
	}
}

func TestExecuteArms(t *testing.T) {
	// execute itself: a root whose run fails returns 2.
	root := newRootCmd()
	root.SetArgs([]string{"serve", "stray-arg"})
	if code := execute(root); code != 2 {
		t.Fatalf("execute error: %d, want 2", code)
	}
	// And a clean run returns the verb's own code.
	root = newRootCmd()
	root.SetArgs([]string{"--version"})
	if code := execute(root); code != 0 {
		t.Fatalf("execute version: %d, want 0", code)
	}
}

func TestMemberConfigArms(t *testing.T) {
	// No XDG and no home: no default path, the verb runs bare.
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("HOME", "")
	t.Setenv("GUILD_TOKEN", "mt_ok")
	st := stubHall(t, `{"nodes":[],"member":"ada"}`, http.StatusOK)
	if code, _, errOut := execGuild(t, "nodes",
		"--hall", st.URL); code != 0 {
		t.Fatalf("no default config: exit %d (%s)", code, errOut)
	}
}

func TestCatalogViewFaults(t *testing.T) {
	clearBareEnv(t)
	// The verb takes no arguments.
	if code, _, errOut := execGuild(t, "catalog", "stray",
		"--state", t.TempDir()); code != 2 {
		t.Fatalf("catalog stray arg: exit %d (%s)", code, errOut)
	}
	// A state dir whose catalog cannot be read.
	dir := t.TempDir()
	f := filepath.Join(dir, "catalog.json")
	if err := os.WriteFile(f, []byte("x"), 0000); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(f, 0000); err != nil {
		t.Fatal(err)
	}
	if code, _, errOut := execGuild(t, "catalog",
		"--state", dir); code != 1 {
		t.Fatalf("unreadable catalog: exit %d (%s)", code, errOut)
	}
	// A corrupt catalog.json.
	if err := os.Chmod(f, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f, []byte("not json"), 0600); err != nil {
		t.Fatal(err)
	}
	if code, _, errOut := execGuild(t, "catalog",
		"--state", dir); code != 1 {
		t.Fatalf("corrupt catalog: exit %d (%s)", code, errOut)
	}
	// No state at all: the manual-dev refusal.
	if code, _, errOut := execGuild(t, "catalog",
		"--state", ""); code != 1 {
		t.Fatalf("no state: exit %d (%s)", code, errOut)
	}
	// A named state dir with nothing in it yet.
	if code, _, errOut := execGuild(t, "catalog",
		"--state", t.TempDir()); code != 1 {
		t.Fatalf("empty state: exit %d (%s)", code, errOut)
	}
}

func TestCatalogFileFaults(t *testing.T) {
	// The persisted catalog cannot be written: a read-only state dir.
	dir := t.TempDir()
	if err := os.Chmod(dir, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0700) })
	if err := persistCatalog(dir, 1,
		oneModelCatalog(), "sig"); err == nil {
		t.Fatal("read-only state dir wrote a catalog")
	}
	// The state dir being empty skips the write entirely.
	if err := persistCatalog("", 1,
		oneModelCatalog(), "sig"); err != nil {
		t.Fatalf("no state dir: %v", err)
	}
	// A read error on an existing file.
	dir = t.TempDir()
	f := filepath.Join(dir, "catalog.json")
	if err := os.WriteFile(f, []byte("x"), 0000); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(f, 0000); err != nil {
		t.Fatal(err)
	}
	if _, _, err := readPersistedCatalog(dir); err == nil {
		t.Fatal("unreadable catalog.json read")
	}
	// An empty state dir reads as absent.
	if _, ok, err := readPersistedCatalog(t.TempDir()); err != nil ||
		ok {
		t.Fatalf("empty state dir: ok=%v err=%v", ok, err)
	}
}

// oneModelCatalog builds a one-model catalog for the persisted-file
// round trips.
func oneModelCatalog() (c protocol.Catalog) {
	c.Models = []protocol.ModelEntry{{ID: "mock-8b-q4"}}
	return c
}

// The cobra root wiring: the daemon-only guard refuses stray args.
func TestServeStrayArgRefused(t *testing.T) {
	if code, _, errOut := execGuild(t, "serve",
		"stray-arg"); code != 2 {
		t.Fatalf("serve stray arg: exit %d (%s)", code, errOut)
	}
}

var _ = cobra.Command{}
