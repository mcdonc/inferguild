package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// attachArgs builds a full attach command minus the named flags,
// each omission case its own run.
func attachArgs(state, engineURL string, extra ...string) []string {
	args := []string{"attach", "--state", state}
	if engineURL != "" {
		args = append(args, "--engine-url", engineURL)
	}
	return append(args, extra...)
}

func TestAttachShapeFaults(t *testing.T) {
	e := newAttachEnv(t)
	// A positional argument: secrets never ride the command line.
	code, _, errOut := execGuild(t, attachArgs(e.state,
		e.engineStub(t), "stray")...)
	if code != 2 {
		t.Fatalf("positional: exit %d (%s)", code, errOut)
	}
	// A broken member config refuses before anything else.
	cfg := writeMemberConfig(t, "bogus_key: 1\n")
	code, _, errOut = execGuild(t, attachArgs(e.state,
		e.engineStub(t), "--config", cfg)...)
	if code != 2 {
		t.Fatalf("bad config: exit %d (%s)", code, errOut)
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	// A bare slash is not an engine URL.
	code, _, errOut = execGuild(t, attachArgs(e.state, "/",
		"--model", "m", "--quant", "q4_0", "--context", "8")...)
	if code != 2 {
		t.Fatalf("bare slash: exit %d (%s)", code, errOut)
	}
	// A fresh machine with neither --model nor an engine config.
	fresh := t.TempDir()
	code, _, errOut = execGuild(t, attachArgs(fresh, "")...)
	if code != 2 {
		t.Fatalf("fresh bare: exit %d (%s)", code, errOut)
	}
	// A --model with no --engine-url.
	code, _, errOut = execGuild(t, attachArgs(fresh, "",
		"--model", "m", "--quant", "q4_0", "--context", "8",
		"--hall", e.hall.srv.URL)...)
	if code != 2 {
		t.Fatalf("model without url: exit %d (%s)", code, errOut)
	}
	// The state dir cannot be created.
	ro := t.TempDir()
	if err := os.Chmod(ro, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(ro, 0700) })
	code, _, errOut = execGuild(t, attachArgs(
		filepath.Join(ro, "sub"), e.engineStub(t))...)
	if code != 1 {
		t.Fatalf("unwritable state: exit %d (%s)", code, errOut)
	}
	// The intake's completeness: each missing flag names itself.
	eng := e.engineStub(t)
	for _, name := range []string{"quant"} {
		args := []string{"attach", "--state", t.TempDir(),
			"--engine-url", eng, "--model", "m",
			"--context", "8", "--hall", e.hall.srv.URL}
		if name != "quant" {
			args = append(args, "--quant", "q4")
		}
		code, _, errOut = execGuild(t, args...)
		if code != 2 || !strings.Contains(errOut, "--"+name) {
			t.Fatalf("missing %s: exit %d (%s)", name, code, errOut)
		}
	}
}

func TestAttachRepointFaults(t *testing.T) {
	e := newAttachEnv(t)
	state := t.TempDir()
	engine := filepath.Join(state, "engine.json")
	// A corrupt engine config: the re-point refuses.
	if err := os.WriteFile(engine, []byte("not json"), 0600); err != nil {
		t.Fatal(err)
	}
	code, _, errOut := execGuild(t, attachArgs(state, e.engineStub(t))...)
	if code != 1 {
		t.Fatalf("repoint corrupt: exit %d (%s)", code, errOut)
	}
}

// Attach with --model over a corrupt engine config: the read that
// resolves the identity default refuses the parse before the
// intake-completeness check and before the write (#562). The
// pre-#562 code reached the intake check first: with no --context
// it exited 2 on the missing fact, never naming the corrupt file.
func TestAttachCorruptConfigRefusesBeforeWrite(t *testing.T) {
	e := newAttachEnv(t)
	if err := os.WriteFile(
		filepath.Join(e.state, "engine.json"), []byte("not json"), 0o600,
	); err != nil {
		t.Fatal(err)
	}
	code, _, errOut := execGuild(t, "attach",
		"--hall", e.hall.srv.URL,
		"--engine-url", e.engineStub(t),
		"--model", "mock-8b-q4",
		"--quant", "q4_0",
		"--state", e.state,
		"--engine", filepath.Join(e.state, "engine.json"))
	if code != 1 {
		t.Fatalf("corrupt config: exit %d, want 1 (%s)", code, errOut)
	}
	if !strings.Contains(errOut, "cannot read") {
		t.Errorf("errOut = %q, want the parse refusal", errOut)
	}
}

func TestAttachIdentityFaults(t *testing.T) {
	e := newAttachEnv(t)
	// --mint and --adopt disagree.
	code, _, errOut := execGuild(t, attachArgs(e.state, "",
		"--mint", "--adopt")...)
	if code != 2 {
		t.Fatalf("mint+adopt: exit %d (%s)", code, errOut)
	}
	// A standing identity, no flags: the note names --mint.
	writeNodeJSON(t, e.state, "n_standing", "ntok")
	code, errOut = e.run(t)
	if code != 0 || !strings.Contains(errOut, "needs --mint") {
		t.Fatalf("standing default: exit %d (%s)", code, errOut)
	}
	// The same standing identity, adopted.
	code, errOut = e.run(t, "--adopt")
	if code != 0 || !strings.Contains(errOut, "keeps its identity") {
		t.Fatalf("adopt standing: exit %d (%s)", code, errOut)
	}
	// A standing identity with an unreachable hall: the mint fails.
	writeNodeJSON(t, e.state, "n_standing", "ntok")
	code, _, errOut = execGuild(t, "attach", "--state", e.state,
		"--engine-url", e.engineStub(t), "--hall", deadHall(),
		"--mint", "--model", "mock-8b-q4",
		"--quant", "q4_0",
		"--context", "8192")
	if code != 1 {
		t.Fatalf("mint unreachable: exit %d (%s)", code, errOut)
	}
}

// mintIdentity called directly: each fault the hall or the disk can
// raise.
func TestMintIdentityFaults(t *testing.T) {
	log := discardLog()
	// The member token is missing.
	cfg := &memberConfig{tokenfile: "/nonexistent.tok"}
	if _, code := mintIdentity(log, cfg, "http://x", "/tmp/x.json",
		""); code != 2 {
		t.Fatalf("missing token: %d", code)
	}
	cfgOK := &memberConfig{token: "mt_mint"}
	// The wire fails.
	if _, code := mintIdentity(log, cfgOK, deadHall(),
		filepath.Join(t.TempDir(), "node.json"), ""); code != 1 {
		t.Fatalf("unreachable: %d", code)
	}
	// The hall refuses the mint.
	st := stubHall(t, "no", http.StatusForbidden)
	if _, code := mintIdentity(log, cfgOK, st.URL,
		filepath.Join(t.TempDir(), "node.json"), ""); code != 1 {
		t.Fatalf("refused: %d", code)
	}
	// The mint reply is corrupt.
	st = stubHall(t, "not json", http.StatusCreated)
	if _, code := mintIdentity(log, cfgOK, st.URL,
		filepath.Join(t.TempDir(), "node.json"), ""); code != 1 {
		t.Fatalf("corrupt mint: %d", code)
	}
	// The mint reply carries no identity.
	st = stubHall(t, `{}`, http.StatusCreated)
	if _, code := mintIdentity(log, cfgOK, st.URL,
		filepath.Join(t.TempDir(), "node.json"), ""); code != 1 {
		t.Fatalf("empty mint: %d", code)
	}
	// The identity cannot be stored.
	st = stubHall(t,
		`{"member":"ada","node_id":"n_x","token":"ntok"}`,
		http.StatusCreated)
	ro := t.TempDir()
	if err := os.Chmod(ro, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(ro, 0700) })
	if _, code := mintIdentity(log, cfgOK, st.URL,
		filepath.Join(ro, "node.json"), ""); code != 1 {
		t.Fatalf("unwritable identity: %d", code)
	}
}

// writeNodeJSON drops a standing identity into the state dir.
func writeNodeJSON(t *testing.T, state, nodeID, token string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(state, "node.json"), []byte(
		`{"node_id":"`+nodeID+`","token":"`+token+`"}`), 0600); err != nil {
		t.Fatal(err)
	}
}

// fetchSigningKey's wire faults, called directly.
func TestFetchSigningKeyFaults(t *testing.T) {
	// The hall is unreachable.
	if _, err := fetchSigningKey(deadHall()); err == nil {
		t.Fatal("dead hall served a key")
	}
	// The body breaks mid-read: the reply claims more than it
	// carries.
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", "128")
			w.WriteHeader(http.StatusOK)
		}))
	t.Cleanup(srv.Close)
	if _, err := fetchSigningKey(srv.URL); err == nil {
		t.Fatal("short body passed")
	}
	// A body past the cap.
	srv2 := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(make([]byte, maxSigningKey+1))
		}))
	t.Cleanup(srv2.Close)
	if _, err := fetchSigningKey(srv2.URL); err == nil ||
		!strings.Contains(err.Error(), "bytes") {
		t.Fatalf("over-cap body: %v", err)
	}
}

// attachPin called directly: the temp pin cannot be created.
func TestAttachPinTempFault(t *testing.T) {
	e := newAttachEnv(t)
	ro := t.TempDir()
	if err := os.Chmod(ro, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(ro, 0700) })
	if code := attachPin(discardLog(), e.hall.srv.URL, ro); code != 1 {
		t.Fatalf("temp pin fault: %d", code)
	}
}

// Attach's mint fails before the hall: a tokenfile that cannot be
// read stops the identity mint, and the refusal is the mint's code.
func TestAttachMintTokenFails(t *testing.T) {
	e := newAttachEnv(t)
	t.Setenv("GUILD_TOKEN", "")
	xdg := os.Getenv("XDG_CONFIG_HOME")
	dir := filepath.Join(xdg, "guild")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(
		cfg, []byte("tokenfile: /nonexistent-attach.tok\n"), 0600,
	); err != nil {
		t.Fatal(err)
	}
	code, errOut := e.run(t)
	if code != 2 {
		t.Fatalf("unreadable tokenfile: exit %d (%s)", code, errOut)
	}
	if !strings.Contains(errOut, "reading the token file") {
		t.Errorf("errOut = %q, want the token-file failure", errOut)
	}
}
