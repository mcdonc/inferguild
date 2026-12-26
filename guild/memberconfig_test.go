package main

// The member config file's tests (issue #226): the file's hall
// fills the flags the command line left alone, the file beats the
// environment, an explicit flag beats the file, the tokenfile step
// or the inline token (#330) supplies the member token, and a
// refusing file (unknown key, empty tokenfile, unreadable path)
// exits 2 with a sentence that names the fault. The daemon-side half
// of the same shape lives in the guildhall package (#193).

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mcdonc/inferguild/guild/internal/creds"
	"github.com/spf13/cobra"
)

// memberStub is a capture server over the member verbs' routes: it
// records the last call's path and Bearer and answers 200 with an
// empty tab, the shape `guild tab` reads.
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
		_, _ = w.Write([]byte(`{}`))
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
// a member with the config file runs `guild tab` with no flags
// and no prompt — the file's hall reaches the call, the
// tokenfile-less key rides $GUILD_TOKEN.
func TestMemberConfigHallFromConfig(t *testing.T) {
	st := newMemberStub(t)
	writeMemberConfig(t, "hall: "+st.srv.URL+"\n")
	t.Setenv("GUILD_TOKEN", "mt_cfg_test")

	code, out, _ := execGuild(t, "tab")
	if code != 0 {
		t.Fatalf("tab with config hall: exit %d, output %s",
			code, out)
	}
	if st.path != "/account/tab" {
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

	code, out, _ := execGuild(t, "tab", "--hall", flagHall.srv.URL)
	if code != 0 {
		t.Fatalf("explicit --hall: exit %d, output %s", code, out)
	}
	if flagHall.path != "/account/tab" {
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

	code, out, _ := execGuild(t, "tab")
	if code != 0 {
		t.Fatalf("config over env: exit %d, output %s", code, out)
	}
	if fileHall.path != "/account/tab" {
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

	code, out, _ := execGuild(t, "tab")
	if code != 0 {
		t.Fatalf("tokenfile key: exit %d, output %s", code, out)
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
			want: "reading the token file",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeMemberConfig(t, tc.body)
			code, _, errOut := execGuild(t, "tab")
			if code != 2 {
				t.Fatalf("exit = %d, want 2", code)
			}
			if !strings.Contains(errOut, tc.want) {
				t.Fatalf("error lacks %q:\n%s", tc.want, errOut)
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
			code, _, errOut := execGuild(t, "tab")
			if code != 2 {
				t.Fatalf("exit = %d, want 2", code)
			}
			if !strings.Contains(errOut, tc.want) {
				t.Fatalf("error lacks %q:\n%s", tc.want, errOut)
			}
		})
	}
}

// TestMemberConfigNoFile pins the no-change path: an empty XDG dir
// (no config file) leaves the verbs exactly as they were — the flag
// and the environment alone carry the invocation. HOME and USERPROFILE
// are emptied too: a developer's real ~/.config/guild/config.yaml
// would otherwise fire the misplaced-config warning (#324) and make
// stderr depend on the home the run happens under.
func TestMemberConfigNoFile(t *testing.T) {
	st := newMemberStub(t)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("GUILD_TOKEN", "mt_nofile_test")
	t.Setenv("GUILD_HALL", "")

	code, out, _ := execGuild(t, "tab", "--hall", st.srv.URL)
	if code != 0 {
		t.Fatalf("no-file run: exit %d, output %s", code, out)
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
	code, _, errOut := execGuild(t, "tab", "--config", missing)
	if code != 2 {
		t.Fatalf("exit = %d, want 2", code)
	}
	if !strings.Contains(errOut, "reading config") {
		t.Fatalf("error lacks the config path:\n%s", errOut)
	}
}

// TestStatusConfigHall pins the `guild status` half: the file's hall
// fills --guildhall when the command line left it alone, and an
// explicit --guildhall still wins. The overlay is the same code the
// member verbs run, over the status command's own hall flag.
func TestStatusConfigHall(t *testing.T) {
	path := writeMemberConfig(t, "hall: https://hall.example\n")

	statusHall := func(args ...string) string {
		cmd := &cobra.Command{Use: "status"}
		cmd.Flags().String("guildhall", "https://default.example", "")
		cmd.Flags().String("config", "", "")
		if err := cmd.ParseFlags(args); err != nil {
			t.Fatal(err)
		}
		_, code := overlayMemberConfig(discardLog(), cmd, explicitFlags(cmd),
			"guildhall")
		if code != 0 {
			t.Fatalf("overlay exit %d", code)
		}
		hall, _ := cmd.Flags().GetString("guildhall")
		return hall
	}

	if got := statusHall("--config", path); got != "https://hall.example" {
		t.Fatalf("config hall = %q, want the file's", got)
	}
	got := statusHall("--config", path, "--guildhall", "https://explicit.example")
	if got != "https://explicit.example" {
		t.Fatalf("explicit hall = %q, want the flag's", got)
	}
}

// TestCatalogApproveConfigHall pins the queue verbs' config overlay:
// the file's hall reaches the approve call when the pair leads, and
// an explicit --hall still beats the file.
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

	code, out, _ := execGuild(t, "catalog", "approve", "alice", "qwen3-14b-q4")
	if code != 0 || fileHall.path != "/catalog/proposals/approve" {
		t.Fatalf("config hall: exit %d, path %s, output %s",
			code, fileHall.path, out)
	}
	if fileHall.bearer != "Bearer mt_cfg_test" {
		t.Fatalf("the key did not ride: %q", fileHall.bearer)
	}

	// The first run already hit fileHall; clear the counters so the
	// second run's hits are the second run's alone.
	fileHall.path, fileHall.bearer = "", ""
	code, out, _ = execGuild(t, "catalog", "approve", "--hall", flagHall.srv.URL,
		"alice", "qwen3-14b-q4")
	if code != 0 || flagHall.path != "/catalog/proposals/approve" {
		t.Fatalf("explicit --hall: exit %d, path %s, output %s",
			code, flagHall.path, out)
	}
	if fileHall.path != "" {
		t.Fatalf("the file's hall overrode the explicit flag: hit %s",
			fileHall.path)
	}
}

// TestReadMemberTokenFile pins the tokenfile reader alone: the trailing
// newline trims, an empty file refuses, an unreadable path refuses,
// and $GUILD_TOKEN still outranks the file.
func TestReadMemberTokenFile(t *testing.T) {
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
		!strings.Contains(err.Error(), "reading the token file") {
		t.Fatalf("missing file: err = %v; want the read refusal", err)
	}

	t.Setenv("GUILD_TOKEN", "mt_env_wins")
	key, err = memberToken(&memberConfig{tokenfile: path})
	if err != nil || key != "mt_env_wins" {
		t.Fatalf("memberToken with env + tokenfile = %q, %v; want the env", key, err)
	}
}

// TestMemberTokenBlankEnvFallsThrough pins the blank-env edge: a
// whitespace-only $GUILD_TOKEN is unset, and the next road answers —
// the tokenfile's key, not an empty Bearer on the wire.
func TestMemberTokenBlankEnvFallsThrough(t *testing.T) {
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "key")
	if err := os.WriteFile(
		keyPath, []byte("mt_tokenfile_key\n"), 0600,
	); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GUILD_TOKEN", "   ")

	key, err := memberToken(&memberConfig{tokenfile: keyPath})
	if err != nil || key != "mt_tokenfile_key" {
		t.Fatalf("blank env + tokenfile = %q, %v; want the tokenfile's key",
			key, err)
	}
	key, err = memberTokenNoStdin(&memberConfig{tokenfile: keyPath})
	if err != nil || key != "mt_tokenfile_key" {
		t.Fatalf("blank env + tokenfile (no stdin) = %q, %v; want the "+
			"tokenfile's key", key, err)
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

	code, _, errOut := execGuild(t, "tab", "--config", "")
	if code != 2 {
		t.Errorf("empty --config: exit %d, want 2; output %s", code, errOut)
	}
	if !strings.Contains(errOut, "names no file") {
		t.Errorf("empty --config error: %q", errOut)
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
		keyPath, []byte("mt_tokenfile_key\n"), 0o600,
	); err != nil {
		t.Fatal(err)
	}
	// stdin: a pipe carrying the API key's shape.
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("sk_piped_token\n")); err != nil {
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
	key, err := memberTokenNoStdin(&memberConfig{tokenfile: keyPath})
	if err != nil || key != "mt_tokenfile_key" {
		t.Fatalf("memberTokenNoStdin: key %q, err %v; want the tokenfile's", key, err)
	}
	buf := make([]byte, 32)
	n, _ := r.Read(buf)
	if n == 0 {
		t.Error("stdin was consumed; memberTokenNoStdin must not read it")
	}
	if string(buf[:n]) != "sk_piped_token\n" {
		t.Errorf("stdin cargo: %q", buf[:n])
	}

	// memberToken: the tokenfile outranks a piped stdin the same way.
	key, err = memberToken(&memberConfig{tokenfile: keyPath})
	if err != nil || key != "mt_tokenfile_key" {
		t.Fatalf("memberToken: key %q, err %v; want the tokenfile's", key, err)
	}
	if n, _ := r.Read(buf); n != 0 {
		t.Errorf("stdin consumed by memberToken: %q", buf[:n])
	}
}

// TestMemberConfigInlineToken pins #330's acceptance core: the
// config carries the key as token, and the member verbs run with no
// tokenfile and no environment — the one-file road.
func TestMemberConfigInlineToken(t *testing.T) {
	st := newMemberStub(t)
	writeMemberConfig(t, "hall: "+st.srv.URL+"\ntoken: mt_inline_key\n")
	t.Setenv("GUILD_TOKEN", "")

	code, out, _ := execGuild(t, "tab")
	if code != 0 {
		t.Fatalf("tab with inline token: exit %d, output %s", code, out)
	}
	if st.bearer != "Bearer mt_inline_key" {
		t.Errorf("bearer %q; want the inline token", st.bearer)
	}
}

// TestMemberConfigBlankTokenIsUnset pins the whitespace edge (#330):
// a token value of only whitespace is unset, the struct's own rule —
// never an empty key on the wire. The tokenfile path refuses an
// empty file; the inline path treats blank as absent and falls to
// the next road.
func TestMemberConfigBlankTokenIsUnset(t *testing.T) {
	cfg, err := parseMemberConfig(
		[]byte("hall: http://h\ntoken: \"   \"\n"), "config.yaml",
	)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if cfg.token != "" {
		t.Errorf("token = %q; want unset", cfg.token)
	}
	if cfg.hall != "http://h" {
		t.Errorf("hall = %q; want the URL", cfg.hall)
	}
}

// TestMemberConfigTokenPrecedence pins the key's resolution order
// (#330): $GUILD_TOKEN, then the config's token, then its
// tokenfile.
func TestMemberConfigTokenPrecedence(t *testing.T) {
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "key")
	if err := os.WriteFile(
		keyPath, []byte("mt_tokenfile_key\n"), 0600,
	); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GUILD_TOKEN", "")

	// token outranks tokenfile.
	key, err := memberToken(&memberConfig{
		token: "mt_inline", tokenfile: keyPath,
	})
	if err != nil || key != "mt_inline" {
		t.Fatalf("token + tokenfile = %q, %v; want the inline token",
			key, err)
	}

	// $GUILD_TOKEN outranks both.
	t.Setenv("GUILD_TOKEN", "mt_env")
	key, err = memberToken(&memberConfig{
		token: "mt_inline", tokenfile: keyPath,
	})
	if err != nil || key != "mt_env" {
		t.Fatalf("env + token + tokenfile = %q, %v; want the env",
			key, err)
	}

	// tokenfile alone keeps working.
	t.Setenv("GUILD_TOKEN", "")
	key, err = memberToken(&memberConfig{tokenfile: keyPath})
	if err != nil || key != "mt_tokenfile_key" {
		t.Fatalf("tokenfile alone = %q, %v; want the file's key",
			key, err)
	}
}

// TestMemberConfigLooseTokenWarning pins #330's permissions
// guardrail as a warning, not a refusal: a config that carries the
// token inline and is not owner-only warns on every verb
// run, and the verb still succeeds. A 0600 config is silent, a config
// without the inline token is silent at any mode, and the warning
// never carries the key.
func TestMemberConfigLooseTokenWarning(t *testing.T) {
	st := newMemberStub(t)
	path := writeMemberConfig(t,
		"hall: "+st.srv.URL+"\ntoken: mt_inline_key\n",
	)
	t.Setenv("GUILD_TOKEN", "")

	// 0600: quiet.
	code, out, errOut := execGuild(t, "tab")
	if code != 0 {
		t.Fatalf("0600 config: exit %d, output %s", code, errOut)
	}
	if strings.Contains(errOut, "chmod") {
		t.Errorf("0600 config warned: %s", errOut)
	}

	// 0644: warns, names the file and the fix, and still runs.
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	code, out, errOut = execGuild(t, "tab")
	if code != 0 {
		t.Fatalf("a loose config warns, it does not refuse: exit %d, "+
			"output %s", code, out)
	}
	if !strings.Contains(errOut, path) ||
		!strings.Contains(errOut, "chmod 600") {
		t.Errorf("the warning does not name the file and the fix:\n%s",
			errOut)
	}
	// #356: the warning is plain text, not a log record, and the
	// fix rides its own line.
	if strings.Contains(errOut, "level=") {
		t.Errorf("the warning is still a log record:\n%s", errOut)
	}
	if !strings.Contains(errOut, "fix: chmod 600") {
		t.Errorf("the warning has no fix line:\n%s", errOut)
	}
	if st.bearer != "Bearer mt_inline_key" {
		t.Errorf("bearer %q; the loose config still supplied the key",
			st.bearer)
	}
	if strings.Contains(errOut, "mt_inline_key") {
		t.Error("the warning leaks the token")
	}

	// A loose config without the inline token stays silent — the
	// #226 shape, world-readable is fine.
	plain := writeMemberConfig(t, "hall: "+st.srv.URL+"\n")
	if err := os.Chmod(plain, 0644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GUILD_TOKEN", "mt_env_key")
	code, out, errOut = execGuild(t, "tab")
	if code != 0 {
		t.Fatalf("plain loose config: exit %d, output %s", code, out)
	}
	if strings.Contains(errOut, "chmod") {
		t.Errorf("a config without the inline token warned: %s", errOut)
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
	code, out, _ := execGuild(t, "catalog", "approve", "--config", path,
		"alice", "qwen3-14b-q4")
	if code != 0 || st.path != "/catalog/proposals/approve" {
		t.Fatalf("seeded --config: exit %d, path %s, output %s",
			code, st.path, out)
	}
}

// TestMemberConfigHomeFallback pins #324's core: with $XDG_CONFIG_HOME
// unset, the default resolves to ~/.config/guild/config.yaml on every
// platform, so the file the docs promise is read. os.UserConfigDir's
// macOS convention (~/Library/Application Support) is gone; the
// resolution is the environment's alone, so this holds wherever the
// suite runs.
func TestMemberConfigHomeFallback(t *testing.T) {
	st := newMemberStub(t)
	home := t.TempDir()
	dir := filepath.Join(home, ".config", "guild")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	body := "hall: " + st.srv.URL + "\n"
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("GUILD_TOKEN", "mt_home_test")

	code, out, _ := execGuild(t, "tab")
	if code != 0 {
		t.Fatalf("tab with the ~/.config fallback: exit %d, output %s",
			code, out)
	}
	if st.path != "/account/tab" {
		t.Fatalf("the ~/.config file was not read: hit %s", st.path)
	}
	if st.bearer != "Bearer mt_home_test" {
		t.Fatalf("the key did not ride the header: %q", st.bearer)
	}
}

// TestMemberConfigMisplacedDiagnostic pins #324's safety net as a
// warning, not a refusal: the default resolves to an absent file
// ($XDG_CONFIG_HOME points at a directory with no guild config), but a
// config sits at the location JOINING.md documents. The XDG override is
// honored — the verb runs off the flag and the environment — while the
// warning names the file that was not read.
func TestMemberConfigMisplacedDiagnostic(t *testing.T) {
	st := newMemberStub(t)
	home := t.TempDir()
	dir := filepath.Join(home, ".config", "guild")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	// The misplaced config carries a key the parser refuses, so the
	// exit-0 check below is what pins "not read": a loader that
	// consulted this file would hit the unknown key and exit 2. A
	// tokenfile could not do this — $GUILD_TOKEN outranks it, so the
	// verb would exit 0 either way and prove nothing.
	path := filepath.Join(dir, "config.yaml")
	body := "hallkey: x\n"
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir()) // set, holds no guild config
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("GUILD_TOKEN", "mt_diag_test")

	code, out, errOut := execGuild(t, "tab", "--hall", st.srv.URL)
	if code != 0 {
		t.Fatalf("a misplaced config warns, it does not refuse: exit %d, "+
			"output %s", code, out)
	}
	if !strings.Contains(errOut, path) {
		t.Fatalf("the warning does not name the unread file:\n%s", errOut)
	}
}

// TestMemberConfigMisplacedDirectoryNoNote pins the IsRegular guard:
// the documented path exists but is a directory, not a config file. The
// note must stay silent — a directory is not "a member config" — and the
// verb runs off the flag and the environment as usual.
func TestMemberConfigMisplacedDirectoryNoNote(t *testing.T) {
	st := newMemberStub(t)
	home := t.TempDir()
	doc := filepath.Join(home, ".config", "guild", "config.yaml")
	if err := os.MkdirAll(doc, 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("GUILD_TOKEN", "mt_dir_test")

	code, out, errOut := execGuild(t, "tab", "--hall", st.srv.URL)
	if code != 0 {
		t.Fatalf("a directory at the documented path: exit %d, output %s",
			code, out)
	}
	if strings.Contains(errOut, "member config exists") {
		t.Fatalf("the note fired for a directory:\n%s", errOut)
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
	writeMemberConfig(t, "hall: http://127.0.0.1:9\ntokenfile: "+keyPath+"\n")

	code, _, errOut := execGuild(t, "tab")
	if code != 1 {
		t.Errorf("dead hall: exit %d, want 1; output %s", code, errOut)
	}
	if !strings.Contains(errOut, "127.0.0.1:9") {
		t.Errorf("the failure did not name the hall: %q", errOut)
	}
	if strings.Contains(errOut, secret) {
		t.Errorf("the key leaked into the error: %q", errOut)
	}
}

// TestStatusConfigHallWiring pins the runStatus wiring the helper
// test cannot: `guild status --config <path>` registers --config on
// its own flag set and hands the file's hall to the ledger half —
// the dead hall's URL appears in the error only if the file's hall
// reached statusLedger through runStatus.
func TestStatusConfigHallWiring(t *testing.T) {
	dir := t.TempDir()
	if err := creds.SaveNew(
		filepath.Join(dir, "node.json"), "n_1", "ntok_a",
	); err != nil {
		t.Fatal(err)
	}
	path := writeMemberConfig(t, "hall: http://127.0.0.1:9\n")

	code, _, errOut := execGuild(t, "status", "--config", path, "--state", dir)
	if code != 1 {
		t.Errorf("status: exit %d, want 1; output %s", code, errOut)
	}
	if !strings.Contains(errOut, "127.0.0.1:9") {
		t.Errorf("the file's hall did not reach the ledger half: %q", errOut)
	}
}
