package main

import (
	"encoding/json"
	"flag"
	"io"
	"maps"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/account"
	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/identity"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/usage"
	"github.com/mcdonc/inferguild/protocol"
)

// TestValidateBillingFlags pins the startup gate on the billing
// flags: each misconfiguration the economics cannot mean is
// refused, and the honest defaults pass.
func TestValidateBillingFlags(t *testing.T) {
	for name, tc := range map[string]struct {
		floor, rate, maxTokens int64
		maxTokS                float64
		wantErr                bool
	}{
		"defaults":       {-100, 1, 2048, 1e6, false},
		"free guild":     {-100, 0, 2048, 1e6, false},
		"floor at zero":  {0, 1, 2048, 1e6, false},
		"band at zero":   {-100, 1, 2048, 0, false},
		"positive floor": {100, 1, 2048, 1e6, true},
		"negative rate":  {-100, -1, 2048, 1e6, true},
		"zero budget":    {-100, 1, 0, 1e6, true},
		"negative band":  {-100, 1, 2048, -1, true},
		"nan band":       {-100, 1, 2048, math.NaN(), true},
		"infinite band":  {-100, 1, 2048, math.Inf(1), true},
	} {
		err := validateBillingFlags(tc.floor, tc.rate, tc.maxTokens, tc.maxTokS)
		if gotErr := err != nil; gotErr != tc.wantErr {
			t.Errorf(
				"%s: validateBillingFlags(%d, %d, %d, %v) = %v, wantErr %t",
				name,
				tc.floor,
				tc.rate,
				tc.maxTokens,
				tc.maxTokS,
				err,
				tc.wantErr,
			)
		}
	}
}

// TestAssuranceFloorFlagValidation pins the boot gate for the moot's
// dispatch floor (#84): the three rungs pass, any other word fails
// loudly at startup — the library's defensive declared-default never
// gets a chance to swallow a typo.
func TestAssuranceFloorFlagValidation(t *testing.T) {
	for _, word := range []string{
		protocol.AssuranceDeclared,
		protocol.AssuranceChallengeVerified,
		protocol.AssuranceHashVerified,
	} {
		if err := validateBootFlags(
			"l",
			"t",
			false,
			"",
			"",
			"",
			"",
			"",
			"",
			"",
			-100,
			1,
			2048,
			1e6,
			"",
			0,
			1,
			word,
			"",
			0,
			0,
		); err != nil {
			t.Errorf("assurance floor %q: %v", word, err)
		}
	}
	for _, word := range []string{
		"",
		"attested",
		"HASH-VERIFIED",
		"hash-verifed",
	} {
		err := validateBootFlags(
			"l",
			"t",
			false,
			"",
			"",
			"",
			"",
			"",
			"",
			"",
			-100,
			1,
			2048,
			1e6,
			"",
			0,
			1,
			word,
			"",
			0,
			0,
		)
		if err == nil {
			t.Errorf("assurance floor %q was accepted", word)
		}
	}
}

// TestChallengesFlagValidation pins the boot gate for the challenge
// probe file (#90): the file needs the guild key that signs its
// sets, and a named file needs positive cadences — a typo'd or
// zeroed cadence fails loudly at startup, not at the first tick.
func TestChallengesFlagValidation(t *testing.T) {
	// No probe file named: every cadence is irrelevant, no key needed.
	if err := validateBootFlags(
		"l",
		"t",
		false,
		"",
		"",
		"",
		"",
		"",
		"",
		"",
		-100,
		1,
		2048,
		1e6,
		"",
		0,
		1,
		"declared",
		"",
		0,
		0,
	); err != nil {
		t.Errorf("no probe file: %v", err)
	}
	// The file with its key and honest cadences passes.
	if err := validateBootFlags(
		"l",
		"t",
		false,
		"",
		"",
		"",
		"k",
		"",
		"",
		"",
		-100,
		1,
		2048,
		1e6,
		"",
		0,
		1,
		"declared",
		"ch.json",
		time.Hour,
		24*time.Hour,
	); err != nil {
		t.Errorf("probe file with key: %v", err)
	}
	// The file without the key is refused — the same guild key signs
	// the catalog, the release set, and every challenge set.
	if err := validateBootFlags(
		"l",
		"t",
		false,
		"",
		"",
		"",
		"",
		"",
		"",
		"",
		-100,
		1,
		2048,
		1e6,
		"",
		0,
		1,
		"declared",
		"ch.json",
		time.Hour,
		24*time.Hour,
	); err == nil {
		t.Error("probe file without --catalog-key was accepted")
	}
	// The cadences must be positive.
	if err := validateBootFlags(
		"l",
		"t",
		false,
		"",
		"",
		"",
		"k",
		"",
		"",
		"",
		-100,
		1,
		2048,
		1e6,
		"",
		0,
		1,
		"declared",
		"ch.json",
		0,
		24*time.Hour,
	); err == nil {
		t.Error("zero --challenge-interval was accepted")
	}
	if err := validateBootFlags(
		"l",
		"t",
		false,
		"",
		"",
		"",
		"k",
		"",
		"",
		"",
		-100,
		1,
		2048,
		1e6,
		"",
		0,
		1,
		"declared",
		"ch.json",
		time.Hour,
		0,
	); err == nil {
		t.Error("zero --challenge-rotate was accepted")
	}
}

// TestRestoreDrill is issue #56's restore drill — the proof a backup
// is not a rumor. Seed a store, snapshot it live, restore it into an
// empty data dir, replay-check the numbers, and serve the guildhall's
// account surface from the restored store. CI runs it with the test
// gate; an operator runs the same drill with `make restore-drill`.
func TestRestoreDrill(t *testing.T) {
	// 1. Seed: members, a floor, and a window of entries — spends,
	// an earn, and one voided burn — the shapes the projection must
	// survive.
	led, err := ledger.Open(filepath.Join(t.TempDir(), "ledger.db"))
	if err != nil {
		t.Fatalf("Open seed store: %v", err)
	}
	for _, m := range []string{"dev", "alice"} {
		if err := led.EnsureMember(m); err != nil {
			t.Fatalf("EnsureMember(%s): %v", m, err)
		}
	}
	if err := led.SetFloor("dev", -100); err != nil {
		t.Fatalf("SetFloor: %v", err)
	}
	seed := []ledger.Entry{
		{
			Debit:  "dev",
			Credit: "alice",
			Groats: 30,
			Kind:   "spend",
			Job:    "drill-1",
			Node:   "n_1",
			Model:  "m1",
		},
		{
			Debit:  "dev",
			Credit: "alice",
			Groats: 12,
			Kind:   "spend",
			Job:    "drill-2",
			Node:   "n_1",
			Model:  "m1",
		},
		{
			Debit:  "alice",
			Credit: "dev",
			Groats: 40,
			Kind:   "earn",
			Node:   "n_1",
			Model:  "m1",
		},
		{
			Debit:  "dev",
			Credit: "alice",
			Groats: 7,
			Kind:   "void",
			Job:    "drill-3",
			Node:   "n_1",
			Model:  "m1",
			Voided: true,
		},
	}
	for i, e := range seed {
		if _, err := led.Append(e); err != nil {
			t.Fatalf("Append #%d: %v", i, err)
		}
	}
	wantBals, err := led.ReplayBalances()
	if err != nil {
		t.Fatalf("ReplayBalances: %v", err)
	}
	wantEntries, err := led.Entries()
	if err != nil {
		t.Fatalf("Entries: %v", err)
	}

	// 2. Snapshot — the same VACUUM INTO the nightly loop runs.
	snap, err := led.Snapshot(t.TempDir())
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if err := led.Close(); err != nil {
		t.Fatalf("Close seed store: %v", err)
	}

	// 3. Restore into an empty data dir — the drill's discipline:
	// a restore never goes over a live store.
	dest := filepath.Join(t.TempDir(), "ledger.db")
	if err := ledger.Restore(snap, dest); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	restored, err := ledger.Open(dest)
	if err != nil {
		t.Fatalf("Open restored store: %v", err)
	}
	t.Cleanup(func() { _ = restored.Close() })

	// 4. Replay sanity: the restored balances equal the seed's, the
	// SQL projection agrees with the journal replay member by member,
	// and the entries came over whole.
	gotBals, err := restored.ReplayBalances()
	if err != nil {
		t.Fatalf("ReplayBalances restored: %v", err)
	}
	if !maps.Equal(gotBals, wantBals) {
		t.Fatalf("restored replay = %v, want %v", gotBals, wantBals)
	}
	for m, want := range wantBals {
		got, err := restored.Balance(m)
		if err != nil {
			t.Fatalf("Balance(%s) restored: %v", m, err)
		}
		if got != want {
			t.Fatalf(
				"restored Balance(%s) = %d, want %d (projection disagrees with replay)",
				m,
				got,
				want,
			)
		}
	}
	gotEntries, err := restored.Entries()
	if err != nil {
		t.Fatalf("Entries restored: %v", err)
	}
	if len(gotEntries) != len(wantEntries) {
		t.Fatalf(
			"restored holds %d entries, want %d",
			len(gotEntries),
			len(wantEntries),
		)
	}
	for i, e := range gotEntries {
		if e.ID != wantEntries[i].ID || e.Kind != wantEntries[i].Kind ||
			e.Groats != wantEntries[i].Groats ||
			e.Voided != wantEntries[i].Voided {
			t.Fatalf("restored entry #%d = %+v, want %+v", i, e, wantEntries[i])
		}
	}

	// 5. Serve: the account surface over the restored store — the
	// guildhall's own status route, a real node credential, the
	// numbers the seed left. A restored ledger the guildhall cannot
	// serve from is still a rumor.
	// An empty tokens store: OpenFile validates an existing file, so
	// the drill writes the empty shape first, exactly the file a
	// fresh deployment's first mint grows from.
	tokensPath := filepath.Join(t.TempDir(), "tokens.json")
	if err := os.WriteFile(tokensPath, []byte("{}"), 0o600); err != nil {
		t.Fatalf("seed tokens file: %v", err)
	}
	nodes, err := identity.OpenFile(tokensPath)
	if err != nil {
		t.Fatalf("identity.OpenFile: %v", err)
	}
	if err := nodes.Mint("n_1", "drill-token"); err != nil {
		t.Fatalf("Mint: %v", err)
	}
	if err := nodes.Bind("n_1", "dev"); err != nil {
		t.Fatalf("Bind: %v", err)
	}
	acct := &account.Surface{
		Nodes:        nodes,
		Ledger:       restored,
		Hub:          hub.New(hub.Config{}),
		FloorDefault: -100,
	}
	mux := http.NewServeMux()
	mux.Handle("GET /account/status", acct.StatusHandler())
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	req, err := http.NewRequest(http.MethodGet, srv.URL+"/account/status", nil)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	req.Header.Set("X-Guild-Node", "n_1")
	req.Header.Set("Authorization", "GuildNode drill-token")
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("GET /account/status: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("GET /account/status = %d %s; want 200", resp.StatusCode, body)
	}
	var got struct {
		Member   string `json:"member"`
		Balance  int64  `json:"balance"`
		Floor    int64  `json:"floor"`
		Earnings int64  `json:"earnings"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if got.Member != "dev" || got.Balance != wantBals["dev"] {
		t.Fatalf(
			"status = %s %d, want dev %d",
			got.Member,
			got.Balance,
			wantBals["dev"],
		)
	}
	if got.Floor != -100 {
		t.Fatalf(
			"status floor = %d, want -100 (the seeded floors row rode the snapshot)",
			got.Floor,
		)
	}
	if got.Earnings != wantEntries[2].Groats {
		t.Fatalf(
			"status earnings = %d, want %d (dev's only credit leg; the voided burn "+
				"pays nothing)",
			got.Earnings,
			wantEntries[2].Groats,
		)
	}
}

// TestSubcommandExitUnknownWord pins the refusal for a bare first
// word that is not a subcommand (#189): the typo'd or nonexistent
// command is refused by name, exit 2 — not silently parsed as a
// daemon flag run, which ended in the confusing "--tokens is
// required" boot gate.
func TestSubcommandExitUnknownWord(t *testing.T) {
	old := os.Args
	os.Args = []string{"guildhall", "badsub"}
	defer func() { os.Args = old }()
	got := captureStderr(t, func() int {
		code, ran := subcommandExit(captureLog())
		if !ran {
			t.Error("subcommandExit() ran = false, want true (the refusal exits)")
		}
		return code
	})
	if got.code != 2 {
		t.Errorf("exit code %d, want 2", got.code)
	}
	if !strings.Contains(got.err, "badsub") {
		t.Errorf("refusal does not name the word: %q", got.err)
	}
	for _, want := range []string{"catalog", "token", "member"} {
		if !strings.Contains(got.err, want) {
			t.Errorf("refusal does not name the subcommand set (%q missing): %q",
				want, got.err)
		}
	}
}

// TestSubcommandExitFlagPassthrough pins the daemon path: a first
// word that is a flag (or no first word at all) is not a subcommand
// run — main parses flags as the daemon (#189).
func TestSubcommandExitFlagPassthrough(t *testing.T) {
	for _, args := range [][]string{
		{"guildhall"},
		{"guildhall", "--addr", "127.0.0.1:0"},
		{"guildhall", "-h"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			old := os.Args
			defer func() { os.Args = old }()
			os.Args = args
			if _, ran := subcommandExit(discardLog()); ran {
				t.Errorf("subcommandExit(%v) ran = true, want false", args)
			}
		})
	}
}

// TestStrayPositional pins the daemon's refusal of a positional word
// left over after flag.Parse (#189's second shape): the daemon takes
// flags only, so a stray word is a usage error naming the word — not
// a silent boot. The empty case is the daemon's honest path.
func TestStrayPositional(t *testing.T) {
	if err := strayPositional(nil); err != nil {
		t.Errorf("strayPositional(nil) = %v, want nil", err)
	}
	if err := strayPositional([]string{}); err != nil {
		t.Errorf("strayPositional([]) = %v, want nil", err)
	}
	err := strayPositional([]string{"badsub"})
	if err == nil {
		t.Fatal("strayPositional([badsub]) = nil, want an error")
	}
	for _, want := range []string{"badsub", "flags only"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("strayPositional error does not mention %q: %v", want, err)
		}
	}
}

// TestUsageListsSubcommands pins the help contract (#189): the
// daemon's usage summary lists every subcommand with a one-line
// purpose, so the one-shot CLIs are discoverable without reading
// main.go. daemonUsage is what usage.SetCommandLine renders as the
// --help summary (the testing binary overrides flag.Usage, so the
// constant is the honest surface). It also renders through the
// usage package to prove the multi-line summary prints intact.
func TestUsageListsSubcommands(t *testing.T) {
	for _, want := range []string{
		"catalog keygen",
		"token issue",
		"member elevate",
		"member list",
		"member disable",
		"gift",  // the founder's gift verb (#263)
		"box",   // the club's account's depth (#264)
		"guild", // the founder's HTTP acts pointer (#191)
	} {
		if !strings.Contains(daemonUsage, want) {
			t.Errorf("daemonUsage does not mention %q:\n%s", want, daemonUsage)
		}
	}
	// The summary renders through usage.Fprint with the "usage: "
	// prefix on the first line and the section intact.
	var buf strings.Builder
	usage.Fprint(&buf, flag.CommandLine, daemonUsage)
	rendered := buf.String()
	if !strings.HasPrefix(rendered, "usage: guildhall [--flags]\n") {
		t.Errorf(
			"rendered usage does not open with the invocation line:\n%s",
			rendered,
		)
	}
	for _, want := range []string{"catalog keygen", "member disable"} {
		if !strings.Contains(rendered, want) {
			t.Errorf("rendered usage lost %q:\n%s", want, rendered)
		}
	}
}
