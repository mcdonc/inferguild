package main

// The member config file's tests (issue #226): the file's hall
// fills the flags the command line left alone, the file beats the
// environment, an explicit flag beats the file, the tokenfile step
// supplies the member token, and a refusing file (unknown key, empty
// tokenfile, unreadable path) exits 2 with a sentence that names the
// fault. The daemon-side half of the same shape lives in the
// guildhall package (#193).

import (
	"flag"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// memberStub is a capture server over the member verbs' routes: it
// records the last call's path and Bearer and answers 200 with an
// empty list, the shape `link list` reads.
type memberStub struct {
	srv    *httptest.Server
	path   string
	bearer string
}

// newMemberStub boots the capture server and closes it with the test.
func newMemberStub(t *testing.T) *memberStub {
	t.Helper()
	st := &memberStub{}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		st.path = r.URL.Path
		st.bearer = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`[]`))
	})
	st.srv = httptest.NewServer(mux)
	t.Cleanup(st.srv.Close)
	return st
}

// writeMemberConfig writes the config file under a fresh temp dir,
// points the XDG default at it, and clears the environment so the
// test's resolution is the file's alone. The body is the file's
// whole content; the tests that name --config write their own file.
func writeMemberConfig(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "guild", "config.yaml")
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("GUILD_TOKEN", "")
	t.Setenv("GUILD_HALL", "")
	return path
}

// TestMemberConfigHallFromConfig pins the acceptance core (#226):
// a member with the config file runs `guild link list` with no
// flags and no prompt — the file's hall reaches the call, the
// tokenfile-less key rides $GUILD_TOKEN.
func TestMemberConfigHallFromConfig(t *testing.T) {
	st := newMemberStub(t)
	writeMemberConfig(t, "hall: "+st.srv.URL+"\n")
	t.Setenv("GUILD_TOKEN", "mt_cfg_test")

	out := captureVerb(t, func() int { return runLinkList(nil) })
	if out.code != 0 {
		t.Fatalf("link list with config hall: exit %d, output %s",
			out.code, out.exit)
	}
	if st.path != "/links" {
		t.Fatalf("the config's hall was not used: hit %s", st.path)
	}
	if st.bearer != "Bearer mt_cfg_test" {
		t.Fatalf("the key did not ride the header: %q", st.bearer)
	}
}

// TestMemberConfigFlagBeatsFile pins the precedence's first half:
// an explicitly set --hall wins over the file's hall.
func TestMemberConfigFlagBeatsFile(t *testing.T) {
	fileHall := newMemberStub(t)
	flagHall := newMemberStub(t)
	writeMemberConfig(t, "hall: "+fileHall.srv.URL+"\n")
	t.Setenv("GUILD_TOKEN", "mt_cfg_test")

	out := captureVerb(t, func() int {
		return runLinkList([]string{"--hall", flagHall.srv.URL})
	})
	if out.code != 0 {
		t.Fatalf("explicit --hall: exit %d, output %s", out.code, out.exit)
	}
	if flagHall.path != "/links" {
		t.Fatalf("the explicit --hall lost: hit %s", flagHall.path)
	}
	if fileHall.path != "" {
		t.Fatalf("the file's hall overrode the flag: hit %s", fileHall.path)
	}
}

// TestMemberConfigBeatsEnv pins the precedence's second half: the
// file's hall wins over $GUILD_HALL, the environment default the
// flag carries.
func TestMemberConfigBeatsEnv(t *testing.T) {
	envHall := newMemberStub(t)
	fileHall := newMemberStub(t)
	writeMemberConfig(t, "hall: "+fileHall.srv.URL+"\n")
	t.Setenv("GUILD_HALL", envHall.srv.URL)
	t.Setenv("GUILD_TOKEN", "mt_cfg_test")

	out := captureVerb(t, func() int { return runLinkList(nil) })
	if out.code != 0 {
		t.Fatalf("config over env: exit %d, output %s", out.code, out.exit)
	}
	if fileHall.path != "/links" {
		t.Fatalf("the file's hall lost to the env: hit %s", fileHall.path)
	}
	if envHall.path != "" {
		t.Fatalf("the env overrode the file: hit %s", envHall.path)
	}
}

// TestMemberConfigTokenfile pins the tokenfile step: the file the config
// names supplies the member token, trimmed, and the environment stays
// out of the way.
func TestMemberConfigTokenfile(t *testing.T) {
	st := newMemberStub(t)
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "member-key")
	err := os.WriteFile(keyPath, []byte("mt_tokenfile_test\n"), 0600)
	if err != nil {
		t.Fatal(err)
	}
	writeMemberConfig(t, "hall: "+st.srv.URL+"\ntokenfile: "+keyPath+"\n")

	out := captureVerb(t, func() int { return runLinkList(nil) })
	if out.code != 0 {
		t.Fatalf("tokenfile key: exit %d, output %s", out.code, out.exit)
	}
	if st.bearer != "Bearer mt_tokenfile_test" {
		t.Fatalf("the tokenfile's key did not ride: %q", st.bearer)
	}
}

// TestMemberConfigTokenfileRefusals pins the tokenfile's two refusals:
// an empty file and an unreadable path both exit 2 and name the
// fault without ever printing a key.
func TestMemberConfigTokenfileRefusals(t *testing.T) {
	dir := t.TempDir()
	emptyPath := filepath.Join(dir, "empty-key")
	if err := os.WriteFile(emptyPath, []byte("  \n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		body string
		want string
	}{
		{
			name: "empty tokenfile",
			body: "tokenfile: " + emptyPath + "\n",
			want: "is empty",
		},
		{
			name: "missing tokenfile",
			body: "tokenfile: " + filepath.Join(dir, "nope") + "\n",
			want: "reading the key file",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeMemberConfig(t, tc.body)
			got := captureVerbErr(t, func() int { return runLinkList(nil) })
			if got.code != 2 {
				t.Fatalf("exit = %d, want 2", got.code)
			}
			if !strings.Contains(got.err, tc.want) {
				t.Fatalf("error lacks %q:\n%s", tc.want, got.err)
			}
		})
	}
}

// TestMemberConfigUnknownKeys pins the refusal of a key the member
// config does not carry, by name — the daemon's rule (#193) — and
// the lowercase hint when the spelling went camelCase.
func TestMemberConfigUnknownKeys(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want string
	}{
		{
			name: "unknown key",
			body: "hallkey: x\n",
			want: "unknown key",
		},
		{
			name: "camelCase key",
			body: "keyFile: x\n",
			want: "lowercase",
		},
		{
			name: "list value",
			body: "hall:\n  - a\n  - b\n",
			want: "single value",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeMemberConfig(t, tc.body)
			got := captureVerbErr(t, func() int { return runLinkList(nil) })
			if got.code != 2 {
				t.Fatalf("exit = %d, want 2", got.code)
			}
			if !strings.Contains(got.err, tc.want) {
				t.Fatalf("error lacks %q:\n%s", tc.want, got.err)
			}
		})
	}
}

// TestMemberConfigNoFile pins the no-change path: an empty XDG dir
// (no config file) leaves the verbs exactly as they were — the flag
// and the environment alone carry the invocation.
func TestMemberConfigNoFile(t *testing.T) {
	st := newMemberStub(t)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("GUILD_TOKEN", "mt_nofile_test")
	t.Setenv("GUILD_HALL", "")

	out := captureVerb(t, func() int {
		return runLinkList([]string{"--hall", st.srv.URL})
	})
	if out.code != 0 {
		t.Fatalf("no-file run: exit %d, output %s", out.code, out.exit)
	}
	if st.bearer != "Bearer mt_nofile_test" {
		t.Fatalf("the key did not ride: %q", st.bearer)
	}
}

// TestMemberConfigExplicitPathMissing pins the explicit file's
// refusal: --config names a file that is not there, and the verb
// refuses instead of falling back to the default.
func TestMemberConfigExplicitPathMissing(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "nope.yaml")
	got := captureVerbErr(t, func() int {
		return runLinkList([]string{"--config", missing})
	})
	if got.code != 2 {
		t.Fatalf("exit = %d, want 2", got.code)
	}
	if !strings.Contains(got.err, "reading config") {
		t.Fatalf("error lacks the config path:\n%s", got.err)
	}
}

// TestMemberConfigMemberDefault pins the founder's default: the
// file's member fills `token issue --label` 's --member, and an
// explicit --member still wins.
func TestMemberConfigMemberDefault(t *testing.T) {
	mux := http.NewServeMux()
	var path, bearer string
	mux.HandleFunc("POST /members/{name}/tokens",
		func(w http.ResponseWriter, r *http.Request) {
			path = r.URL.Path
			bearer = r.Header.Get("Authorization")
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(
				`{"member":"ada","label":"laptop-openai","token":"st_test"}`))
		})
	mux.HandleFunc("POST /tokens", func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		bearer = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(
			`{"member":"ada","label":"laptop-openai","token":"st_test"}`))
	})
	st := httptest.NewServer(mux)
	t.Cleanup(st.Close)

	writeMemberConfig(t, "hall: "+st.URL+"\nmember: ada\n")
	t.Setenv("GUILD_TOKEN", "mt_cfg_test")

	out := captureVerb(t, func() int {
		return runIssue([]string{"--label", "laptop-openai"})
	})
	if out.code != 0 || path != "/members/ada/tokens" {
		t.Fatalf("config member: exit %d, path %s, output %s",
			out.code, path, out.exit)
	}
	if bearer != "Bearer mt_cfg_test" {
		t.Fatalf("the key did not ride: %q", bearer)
	}

	// The explicit --member beats the file.
	path = ""
	out = captureVerb(t, func() int {
		return runIssue([]string{
			"--member", "bob", "--label", "laptop-openai",
		})
	})
	if out.code != 0 || path != "/members/bob/tokens" {
		t.Fatalf("explicit member: exit %d, path %s, output %s",
			out.code, path, out.exit)
	}
}

// TestStatusConfigHall pins the `guild status` half: the file's hall
// fills --guildhall when the command line left it alone, and an
// explicit --guildhall still wins. The overlay is the same code the
// member verbs run, over the status flag set's own hall flag.
func TestStatusConfigHall(t *testing.T) {
	path := writeMemberConfig(t, "hall: https://hall.example\n")

	statusHall := func(args ...string) string {
		fs := flag.NewFlagSet("guild status", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		hall := fs.String("guildhall", "https://default.example", "")
		fs.String("config", "", "")
		if err := fs.Parse(args); err != nil {
			t.Fatal(err)
		}
		_, code := overlayMemberConfig(fs, explicitFlags(fs), "guildhall")
		if code != 0 {
			t.Fatalf("overlay exit %d", code)
		}
		return *hall
	}

	if got := statusHall("--config", path); got != "https://hall.example" {
		t.Fatalf("config hall = %q, want the file's", got)
	}
	got := statusHall("--config", path, "--guildhall", "https://explicit.example")
	if got != "https://explicit.example" {
		t.Fatalf("explicit hall = %q, want the flag's", got)
	}
}

// TestCatalogApproveConfigHall pins the two-pass verbs (#191's
// pair-behind-flags shape): the file's hall reaches the approve call
// when the pair leads, and a --hall set in the first pass still
// beats the file.
func TestCatalogApproveConfigHall(t *testing.T) {
	approveStub := func(t *testing.T) *memberStub {
		t.Helper()
		st := &memberStub{}
		mux := http.NewServeMux()
		mux.HandleFunc("POST /catalog/proposals/approve",
			func(w http.ResponseWriter, r *http.Request) {
				st.path = r.URL.Path
				st.bearer = r.Header.Get("Authorization")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"ok":true}`))
			})
		srv := httptest.NewServer(mux)
		t.Cleanup(srv.Close)
		st.srv = srv
		return st
	}

	fileHall := approveStub(t)
	flagHall := approveStub(t)
	writeMemberConfig(t, "hall: "+fileHall.srv.URL+"\n")
	t.Setenv("GUILD_TOKEN", "mt_cfg_test")

	out := captureVerb(t, func() int {
		return runCatalogApprove([]string{"alice", "qwen3-14b-q4"})
	})
	if out.code != 0 || fileHall.path != "/catalog/proposals/approve" {
		t.Fatalf("config hall: exit %d, path %s, output %s",
			out.code, fileHall.path, out.exit)
	}
	if fileHall.bearer != "Bearer mt_cfg_test" {
		t.Fatalf("the key did not ride: %q", fileHall.bearer)
	}

	// The first run already hit fileHall; clear the counters so the
	// second run's hits are the second run's alone.
	fileHall.path, fileHall.bearer = "", ""
	out = captureVerb(t, func() int {
		return runCatalogApprove([]string{
			"--hall", flagHall.srv.URL, "alice", "qwen3-14b-q4",
		})
	})
	if out.code != 0 || flagHall.path != "/catalog/proposals/approve" {
		t.Fatalf("first-pass --hall: exit %d, path %s, output %s",
			out.code, flagHall.path, out.exit)
	}
	if fileHall.path != "" {
		t.Fatalf("the file's hall overrode the first-pass flag: hit %s",
			fileHall.path)
	}
}

// TestReadMemberKeyFile pins the tokenfile reader alone: the trailing
// newline trims, an empty file refuses, an unreadable path refuses,
// and $GUILD_TOKEN still outranks the file.
func TestReadMemberKeyFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "key")
	if err := os.WriteFile(path, []byte("mt_abc\n\n"), 0600); err != nil {
		t.Fatal(err)
	}
	key, err := readMemberTokenFile(path)
	if err != nil || key != "mt_abc" {
		t.Fatalf("readMemberTokenFile = %q, %v; want mt_abc, nil", key, err)
	}

	empty := filepath.Join(dir, "empty")
	if err := os.WriteFile(empty, []byte("\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := readMemberTokenFile(empty); err == nil ||
		!strings.Contains(err.Error(), "empty") {
		t.Fatalf("empty file: err = %v; want the empty refusal", err)
	}

	if _, err := readMemberTokenFile(filepath.Join(dir, "nope")); err == nil ||
		!strings.Contains(err.Error(), "reading the key file") {
		t.Fatalf("missing file: err = %v; want the read refusal", err)
	}

	t.Setenv("GUILD_TOKEN", "mt_env_wins")
	key, err = memberToken(path)
	if err != nil || key != "mt_env_wins" {
		t.Fatalf("memberToken with env + tokenfile = %q, %v; want the env", key, err)
	}
}

// TestMemberConfigEmptyExplicitPathRefuses pins the shell-bug case:
// `--config ""` — an unset variable expanded into the flag — refuses
// instead of silently activating the XDG default. The default is
// what you get by not setting the flag, not by setting it to nothing.
func TestMemberConfigEmptyExplicitPathRefuses(t *testing.T) {
	st := newMemberStub(t)
	writeMemberConfig(t, "hall: "+st.srv.URL+"\n")
	t.Setenv("GUILD_TOKEN", "mt_cfg_test")

	got := captureVerbErr(t, func() int {
		return runLinkList([]string{"--config", ""})
	})
	if got.code != 2 {
		t.Errorf("empty --config: exit %d, want 2; output %s", got.code, got.err)
	}
	if !strings.Contains(got.err, "names no file") {
		t.Errorf("empty --config error: %q", got.err)
	}
	if st.path != "" {
		t.Errorf("the default file was read: hit %s", st.path)
	}
}

// TestMemberKeyNoStdinCargoGuard pins the property memberTokenNoStdin
// exists for: the API key a revoke pipes on stdin and the
// member token are different secrets, and the key resolver never reads
// stdin — the tokenfile (or $GUILD_TOKEN) supplies the key, and the
// piped cargo stays on the token channel.
func TestMemberKeyNoStdinCargoGuard(t *testing.T) {
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "key")
	if err := os.WriteFile(
		keyPath, []byte("mt_keyfile_key\n"), 0o600,
	); err != nil {
		t.Fatal(err)
	}
	// stdin: a pipe carrying the API key's shape.
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("st_piped_token\n")); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	old := os.Stdin
	os.Stdin = r
	t.Cleanup(func() {
		os.Stdin = old
		_ = r.Close()
	})
	t.Setenv("GUILD_TOKEN", "")

	// memberTokenNoStdin: the tokenfile supplies the key; the pipe is
	// never read — its cargo is still there.
	key, err := memberTokenNoStdin(keyPath)
	if err != nil || key != "mt_keyfile_key" {
		t.Fatalf("memberTokenNoStdin: key %q, err %v; want the tokenfile's", key, err)
	}
	buf := make([]byte, 32)
	n, _ := r.Read(buf)
	if n == 0 {
		t.Error("stdin was consumed; memberTokenNoStdin must not read it")
	}
	if string(buf[:n]) != "st_piped_token\n" {
		t.Errorf("stdin cargo: %q", buf[:n])
	}

	// memberToken: the tokenfile outranks a piped stdin the same way.
	key, err = memberToken(keyPath)
	if err != nil || key != "mt_keyfile_key" {
		t.Fatalf("memberToken: key %q, err %v; want the tokenfile's", key, err)
	}
	if n, _ := r.Read(buf); n != 0 {
		t.Errorf("stdin consumed by memberToken: %q", buf[:n])
	}
}

// TestCatalogApproveConfigSeed pins the --config-seeded second pass:
// --config ahead of the pair parses in the first pass, and the
// second parse — the one that reads the pair as positionals — must
// carry it, or the file's hall is lost on exactly the call shape
// the two-pass design exists for.
func TestCatalogApproveConfigSeed(t *testing.T) {
	st := &memberStub{}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /catalog/proposals/approve",
		func(w http.ResponseWriter, r *http.Request) {
			st.path = r.URL.Path
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		})
	st.srv = httptest.NewServer(mux)
	t.Cleanup(st.srv.Close)

	path := writeMemberConfig(t, "hall: "+st.srv.URL+"\n")
	t.Setenv("GUILD_TOKEN", "mt_cfg_test")
	out := captureVerb(t, func() int {
		return runCatalogApprove([]string{"--config", path, "alice", "qwen3-14b-q4"})
	})
	if out.code != 0 || st.path != "/catalog/proposals/approve" {
		t.Fatalf("seeded --config: exit %d, path %s, output %s",
			out.code, st.path, out.exit)
	}
}

// TestMemberKeyNeverLeaks pins the security property the tokenfile
// step promises: a real key in the tokenfile, an adjacent failure
// (the hall unreachable), and the key appears nowhere in the error.
func TestMemberKeyNeverLeaks(t *testing.T) {
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "key")
	const secret = "mt_secret_key_never_leaks"
	if err := os.WriteFile(keyPath, []byte(secret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeMemberConfig(t, "hall: http://127.0.0.1:9\nkeyfile: "+keyPath+"\n")

	got := captureVerbErr(t, func() int { return runLinkList(nil) })
	if got.code != 1 {
		t.Errorf("dead hall: exit %d, want 1; output %s", got.code, got.err)
	}
	if !strings.Contains(got.err, "127.0.0.1:9") {
		t.Errorf("the failure did not name the hall: %q", got.err)
	}
	if strings.Contains(got.err, secret) {
		t.Errorf("the key leaked into the error: %q", got.err)
	}
}

// TestStatusConfigHallWiring pins the runStatus wiring the helper
// test cannot: `guild status --config <path>` registers --config on
// its own flag set and hands the file's hall to the ledger half —
// the dead hall's URL appears in the error only if the file's hall
// reached statusLedger through runStatus.
func TestStatusConfigHallWiring(t *testing.T) {
	dir := t.TempDir()
	tokPath := filepath.Join(dir, "tokens.json")
	if err := os.WriteFile(
		tokPath, []byte(`{"n_1": "ntok_a"}`), 0o600,
	); err != nil {
		t.Fatal(err)
	}
	path := writeMemberConfig(t, "hall: http://127.0.0.1:9\n")

	got := captureVerbErr(t, func() int {
		return runStatus([]string{
			"--config", path, "--node", "n_1", "--tokens", tokPath,
		})
	})
	if got.code != 1 {
		t.Errorf("status: exit %d, want 1; output %s", got.code, got.err)
	}
	if !strings.Contains(got.err, "127.0.0.1:9") {
		t.Errorf("the file's hall did not reach the ledger half: %q", got.err)
	}
}
