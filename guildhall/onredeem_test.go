package main

// The on-redeem hook's tests (#573): the hook fires after the
// grant commits on both redeem doors, the identity arrives as
// separate argv entries a shell can never reinterpret, a failing
// command never fails the redeem, and a refusal never runs the
// command at all.

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/credstore"
	"github.com/mcdonc/inferguild/internal/foyer"
	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/invite"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/membertoken"
	"github.com/mcdonc/inferguild/internal/testutil"
)

// hookScript writes an executable /bin/sh script holding body and
// returns its path. The hook exec's it directly — the script is the
// deployment's command in miniature.
func hookScript(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "hook.sh")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatalf("write hook script: %v", err)
	}
	return path
}

// hookHall is the signup hall with the on-redeem hook wired into
// both redeem doors: the signup page's mint (signupOf) and the
// member API's redeem route. The senders the hook rides are the
// hall's own, so the fixture's goroutine is the production one.
func hookHall(
	t *testing.T, cmd string,
) (
	srv *httptest.Server,
	memberTokens membertoken.Store,
	fkey string,
	sink *lockedBuffer,
) {
	ctx := context.Background()
	t.Helper()
	led, err := ledger.Open(ctx, filepath.Join(t.TempDir(), "ledger.db"))
	if err != nil {
		t.Fatalf("ledger.Open: %v", err)
	}
	t.Cleanup(func() { _ = led.Close() })
	memberTokens = credstore.NewMemberTokens(led)
	apiKeys := credstore.NewAPIKeys(led)
	if err := led.EnsureMember(ctx, "founder"); err != nil {
		t.Fatalf("EnsureMember: %v", err)
	}
	fkey, err = memberTokens.Issue(ctx, "founder")
	if err != nil {
		t.Fatalf("Issue(founder): %v", err)
	}
	var b lockedBuffer
	log := bufferLogger(&b)
	sink = &b
	h := hub.New(hub.Config{})
	t.Cleanup(func() { h.Close() })
	senders := newMailSenders(log)
	hook := onRedeemHookOf(cmd, log, senders)
	isurf := &inviteSurface{
		memberTokens: memberTokens, led: led, base: "http://hall.example",
		guild: "Longhall", limits: invite.Limits{},
		founder: "founder", sender: nil, mailOff: "--smtp-addr",
		log: log, floorDefault: -100, senders: senders, onRedeem: hook,
	}
	msurf := memberWiringOf(memberTokens, apiKeys, led, "founder", -100,
		isurf.badgesOf, 0, hook, log)
	mux := http.NewServeMux()
	mux.Handle("/node", h.Handler())
	mountInvitationRoutes(mux, isurf)
	mountFoyerSurface(mux, &foyer.Surface{
		Name: "Longhall", Origin: "http://hall.example",
		InviteLookup: inviteLookupOf(led, log),
		Signup:       signupOf(isurf),
	}, "")
	mountMemberRoutes(mux, msurf)
	srv = httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return
}

// waitHookArgv waits for the hook's argv file to hold exactly the
// six entries the hook passes, and returns them. The run rides its
// own goroutine, so the file's arrival is the fact to wait on.
func waitHookArgv(t *testing.T, argvPath string) []string {
	t.Helper()
	var lines []string
	ok := testutil.WaitUntil(5*time.Second, func() bool {
		b, err := os.ReadFile(argvPath)
		if err != nil {
			return false
		}
		lines = strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
		return len(lines) == 6
	})
	if !ok {
		t.Fatalf("the hook's argv never landed (got %q)", lines)
	}
	return lines
}

func TestOnRedeemHookFiresOnSignupRedeem(t *testing.T) {
	argvPath := filepath.Join(t.TempDir(), "argv.txt")
	hook := hookScript(t, "printf '%s\\n' \"$@\" >> "+argvPath)
	srv, memberTokens, fkey, sink := hookHall(t, hook)
	code := selfInvite(t, srv, fkey, "cy", "cy@example.com")

	sc, body := plainDo(t, srv, http.MethodPost,
		"/signup/"+code, "name=cy&agree=yes")
	if sc != http.StatusCreated {
		t.Fatalf("signup redeem: %d %s", sc, body)
	}
	var reply struct {
		Member string `json:"member"`
		Token  string `json:"token"`
	}
	if err := json.Unmarshal([]byte(body), &reply); err != nil {
		t.Fatalf("decode reply: %v (%s)", err, body)
	}
	if _, ok := memberTokens.Lookup(context.Background(), reply.Token); !ok {
		t.Fatalf("the hook's redeem minted no working member token")
	}

	want := []string{
		"--member", "cy", "--email", "cy@example.com", "--code", code,
	}
	if got := waitHookArgv(t, argvPath); !slices.Equal(got, want) {
		t.Fatalf("hook argv = %q, want %q", got, want)
	}
	if !testutil.WaitUntil(5*time.Second, func() bool {
		return strings.Contains(sink.String(), "on-redeem hook ran")
	}) {
		t.Fatalf("the outcome never logged:\n%s", sink.String())
	}
}

func TestOnRedeemHookFiresOnApiRedeem(t *testing.T) {
	argvPath := filepath.Join(t.TempDir(), "argv.txt")
	hook := hookScript(t, "printf '%s\\n' \"$@\" >> "+argvPath)
	srv, memberTokens, fkey, _ := hookHall(t, hook)
	code := selfInvite(t, srv, fkey, "cy", "cy@example.com")

	sc, body := inviteDo(t, srv, "", http.MethodPost,
		"/invite/"+code+"/redeem", `{"name":"cy"}`)
	if sc != http.StatusCreated {
		t.Fatalf("api redeem: %d %s", sc, body)
	}
	var reply struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal([]byte(body), &reply); err != nil {
		t.Fatalf("decode reply: %v (%s)", err, body)
	}
	if _, ok := memberTokens.Lookup(context.Background(), reply.Token); !ok {
		t.Fatalf("the hook's redeem minted no working member token")
	}

	want := []string{
		"--member", "cy", "--email", "cy@example.com", "--code", code,
	}
	if got := waitHookArgv(t, argvPath); !slices.Equal(got, want) {
		t.Fatalf("hook argv = %q, want %q", got, want)
	}
}

func TestOnRedeemHookFailureDoesNotFailRedeem(t *testing.T) {
	hook := hookScript(t, "echo 'boom: no realm key' >&2\nexit 1")
	srv, memberTokens, fkey, sink := hookHall(t, hook)
	code := selfInvite(t, srv, fkey, "cy", "cy@example.com")

	sc, body := plainDo(t, srv, http.MethodPost,
		"/signup/"+code, "name=cy&agree=yes")
	if sc != http.StatusCreated {
		t.Fatalf("the failing hook failed the redeem: %d %s", sc, body)
	}
	var reply struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal([]byte(body), &reply); err != nil {
		t.Fatalf("decode reply: %v (%s)", err, body)
	}
	if _, ok := memberTokens.Lookup(context.Background(), reply.Token); !ok {
		t.Fatalf("the membership did not stand behind the failing hook")
	}
	if !testutil.WaitUntil(5*time.Second, func() bool {
		s := sink.String()
		return strings.Contains(s, "on-redeem hook failed") &&
			strings.Contains(s, "boom: no realm key")
	}) {
		t.Fatalf("the failure and its stderr never logged:\n%s", sink.String())
	}
}

func TestOnRedeemHookStaysSilentOnRefusal(t *testing.T) {
	argvPath := filepath.Join(t.TempDir(), "argv.txt")
	hook := hookScript(t, "printf '%s\\n' \"$@\" >> "+argvPath)
	srv, _, fkey, _ := hookHall(t, hook)
	code := selfInvite(t, srv, fkey, "cy", "cy@example.com")

	// The refusal: the typed name is not the attested invitee, so
	// the redeem is refused before the grant and the hook must not
	// run.
	sc, body := plainDo(t, srv, http.MethodPost,
		"/signup/"+code, "name=mallory&agree=yes")
	if sc != http.StatusForbidden {
		t.Fatalf("name mismatch: %d %s", sc, body)
	}

	// The same code then redeems cleanly. The six lines pin the
	// harness observing a hook write at all; the settle below is
	// what pins the refusal adding none.
	sc, body = plainDo(t, srv, http.MethodPost,
		"/signup/"+code, "name=cy&agree=yes")
	if sc != http.StatusCreated {
		t.Fatalf("the clean redeem after a refusal: %d %s", sc, body)
	}
	want := []string{
		"--member", "cy", "--email", "cy@example.com", "--code", code,
	}
	if got := waitHookArgv(t, argvPath); !slices.Equal(got, want) {
		t.Fatalf("hook argv = %q, want one run's worth %q", got, want)
	}

	// A single read cannot settle this: a hook that also fired on
	// the refusal writes the same six lines (it reads the attested
	// invitee, not the typed name), so a read can land in the
	// transient six-line window between the two runs and pass. Settle
	// past the point a second run would have appended, then re-read:
	// the file stays at one run's six lines.
	time.Sleep(200 * time.Millisecond)
	b, err := os.ReadFile(argvPath)
	if err != nil {
		t.Fatalf("read argv: %v", err)
	}
	lines := strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
	if !slices.Equal(lines, want) {
		t.Fatalf("the refused redeem added a hook run: %d lines %q",
			len(lines), lines)
	}
}

func TestOnRedeemHookRunsOncePerRedemption(t *testing.T) {
	argvPath := filepath.Join(t.TempDir(), "argv.txt")
	hook := hookScript(t, "printf '%s\\n' \"$@\" >> "+argvPath)
	srv, _, fkey, _ := hookHall(t, hook)
	code := selfInvite(t, srv, fkey, "cy", "cy@example.com")

	// Door one: the signup page's mint redeems the code and fires
	// the hook exactly once.
	sc, body := plainDo(t, srv, http.MethodPost,
		"/signup/"+code, "name=cy&agree=yes")
	if sc != http.StatusCreated {
		t.Fatalf("signup redeem: %d %s", sc, body)
	}
	want := []string{
		"--member", "cy", "--email", "cy@example.com", "--code", code,
	}
	if got := waitHookArgv(t, argvPath); !slices.Equal(got, want) {
		t.Fatalf("the first door's hook = %q, want %q", got, want)
	}

	// Door two: the member API's redeem route sees the spent code
	// and refuses before the grant, so the hook must not run again.
	sc, body = inviteDo(t, srv, "", http.MethodPost,
		"/invite/"+code+"/redeem", `{"name":"cy"}`)
	if sc != http.StatusNotFound {
		t.Fatalf("the spent code: %d %s; want the unknown-code refusal",
			sc, body)
	}

	// Settle past the point any wrongly-fired second run would
	// have written (door one's run lands in well under this), then
	// pin the file at the first door's single run.
	time.Sleep(200 * time.Millisecond)
	b, err := os.ReadFile(argvPath)
	if err != nil {
		t.Fatalf("read argv: %v", err)
	}
	lines := strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
	if !slices.Equal(lines, want) {
		t.Fatalf("the hook ran %d times for one redemption: %q",
			len(lines), lines)
	}
}

func TestOnRedeemHookPassesIdentityAsSingleArgv(t *testing.T) {
	argvPath := filepath.Join(t.TempDir(), "argv.txt")
	pwned := filepath.Join(t.TempDir(), "pwned")
	evil := "cy$(touch " + pwned + ")"
	hook := hookScript(t, "printf '%s\\n' \"$@\" >> "+argvPath)
	srv, _, fkey, _ := hookHall(t, hook)
	code := selfInvite(t, srv, fkey, evil, "cy@example.com")

	sc, body := inviteDo(t, srv, "", http.MethodPost,
		"/invite/"+code+"/redeem", `{"name":"`+evil+`"}`)
	if sc != http.StatusCreated {
		t.Fatalf("api redeem: %d %s", sc, body)
	}
	got := waitHookArgv(t, argvPath)
	want := []string{
		"--member", evil, "--email", "cy@example.com", "--code", code,
	}
	if !slices.Equal(got, want) {
		t.Fatalf("hook argv = %q, want the name as one entry %q", got, want)
	}
	if _, err := os.Stat(pwned); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("shell metacharacters executed: %s exists", pwned)
	}
}

func TestOnRedeemHookOf(t *testing.T) {
	log := discardLogger()
	senders := newMailSenders(log)
	for _, blank := range []string{"", "   "} {
		if h := onRedeemHookOf(blank, log, senders); h != nil {
			t.Errorf("onRedeemHookOf(%q) mounted a hook", blank)
		}
	}
	h := onRedeemHookOf("/bin/true", log, senders)
	if h == nil || h.cmd != "/bin/true" || h.log != log || h.senders != senders {
		t.Fatalf("onRedeemHookOf did not carry the flag, log, and senders")
	}
	// The nil hook is the flag's absence: redeeming with it is the
	// no-hook shape, and the nil receiver answers the same call.
	var none *onRedeemHook
	none.redeem(nil)
}

func TestOnRedeemCmdValidation(t *testing.T) {
	base := func() inviteCfg {
		return inviteCfg{
			sponsorPct: 10, cosignerPct: 50,
			sponsorWait:  90 * 24 * time.Hour,
			cosignerWait: 180 * 24 * time.Hour,
		}
	}
	good := hookScript(t, "exit 0")
	c := base()
	c.onRedeemCmd = good
	if err := c.validate(); err != nil {
		t.Fatalf("executable hook command refused: %v", err)
	}
	empty := base()
	if err := empty.validate(); err != nil {
		t.Fatalf("no hook command refused: %v", err)
	}
	missing := base()
	missing.onRedeemCmd = filepath.Join(t.TempDir(), "no-such-hook")
	err := missing.validate()
	if err == nil || !strings.Contains(err.Error(), "--on-redeem-cmd") {
		t.Fatalf("missing hook command: %v; want the flag named", err)
	}
	plain := filepath.Join(t.TempDir(), "not-executable")
	if err := os.WriteFile(plain, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	c2 := base()
	c2.onRedeemCmd = plain
	if err := c2.validate(); err == nil {
		t.Fatalf("non-executable hook command accepted")
	}
	// The flag's own shape is the same rule the boot gate holds.
	if err := validateOnRedeemCmd(good); err != nil {
		t.Fatalf("validateOnRedeemCmd refused the executable: %v", err)
	}
	if err := validateOnRedeemCmd(""); err != nil {
		t.Fatalf("validateOnRedeemCmd refused the empty: %v", err)
	}
	if err := validateOnRedeemCmd(missing.onRedeemCmd); err == nil {
		t.Fatalf("validateOnRedeemCmd accepted the missing")
	}
}
