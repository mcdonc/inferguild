package main

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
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
	"github.com/mcdonc/inferguild/protocol"
)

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

func TestChallengesFlagValidation(t *testing.T) {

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

func TestRestoreDrill(t *testing.T) {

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

	snap, err := led.Snapshot(t.TempDir())
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if err := led.Close(); err != nil {
		t.Fatalf("Close seed store: %v", err)
	}

	dest := filepath.Join(t.TempDir(), "ledger.db")
	if err := ledger.Restore(snap, dest); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	restored, err := ledger.Open(dest)
	if err != nil {
		t.Fatalf("Open restored store: %v", err)
	}
	t.Cleanup(func() { _ = restored.Close() })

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

func TestUnknownWordRefused(t *testing.T) {
	code, _, errOut := execGuildhall(t, "badsub")
	if code != 2 {
		t.Errorf("exit code %d, want 2", code)
	}
	if !strings.Contains(errOut, "badsub") {
		t.Errorf("refusal does not name the word: %q", errOut)
	}
	for _, want := range []string{"catalog", "token", "member"} {
		if !strings.Contains(errOut, want) {
			t.Errorf("refusal does not name the subcommand set (%q missing): %q",
				want, errOut)
		}
	}
}

func TestDaemonPathFromFlags(t *testing.T) {
	for _, args := range [][]string{
		{},
		{"--addr", "127.0.0.1:0"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			code, _, errOut := execGuildhall(t, args...)
			if code != 2 || !strings.Contains(errOut, "--ledger") {
				t.Errorf("daemon path (%v): exit %d, stderr %q",
					args, code, errOut)
			}
		})
	}

	code, out, _ := execGuildhall(t, "-h")
	if code != 0 || !strings.Contains(out, "Available Commands") {
		t.Errorf("guildhall -h: exit %d, help %q", code, out)
	}
}

func TestNodeTokenSeedLogsUnderNewName(t *testing.T) {
	dir := t.TempDir()
	led, err := ledger.Open(filepath.Join(dir, "ledger.db"))
	if err != nil {
		t.Fatalf("open ledger: %v", err)
	}
	t.Cleanup(func() { led.Close() })

	seedPath := filepath.Join(dir, "node-tokens.json")
	seed := []byte(`{"n_1": "ntok_1"}`)
	if err := os.WriteFile(seedPath, seed, 0o600); err != nil {
		t.Fatalf("write node-tokens file: %v", err)
	}

	var logs bytes.Buffer
	store := openNodeStore(
		slog.New(slog.NewTextHandler(&logs, nil)),
		serverCfg{nodeTokensPath: seedPath},
		led,
	)
	if store == nil {
		t.Fatalf("openNodeStore refused the seed; logs:\n%s", logs.String())
	}

	out := logs.String()
	if !strings.Contains(out, "node-token") {
		t.Errorf("the seed log line does not carry the node-token name:\n%s", out)
	}
	if strings.Contains(out, "node credentials") ||
		strings.Contains(out, "the tokens file") {
		t.Errorf("the seed log line still uses the pre-rename wording:\n%s", out)
	}

	tok, member, ok, _ := store.Lookup("n_1")
	if !ok {
		t.Fatalf("the seeded node does not authenticate")
	}
	if tok != identity.Fingerprint("ntok_1") {
		t.Errorf("ledger holds %q, want the seeded token's fingerprint", tok)
	}
	if member != "" {
		t.Errorf("member = %q, want empty for the flat seed shape", member)
	}
}

func TestNodeTokensFlagSurface(t *testing.T) {
	code, _, errOut := execGuildhall(t, "--tokens", "x")
	if code != 2 {
		t.Errorf("exit code %d, want 2", code)
	}
	if !strings.Contains(errOut, "unknown flag") ||
		!strings.Contains(errOut, "--tokens") {
		t.Errorf("--tokens refusal: %q", errOut)
	}

	code, _, errOut = execGuildhall(t, "--node-tokens")
	if code != 2 {
		t.Errorf("exit code %d, want 2", code)
	}
	if !strings.Contains(errOut, "flag needs an argument") ||
		!strings.Contains(errOut, "--node-tokens") {
		t.Errorf("--node-tokens complaint: %q", errOut)
	}
}

func TestStrayPositionalRefused(t *testing.T) {
	root := newRootCmd()
	if err := daemonArgs(root, nil); err != nil {
		t.Errorf("daemonArgs(nil) = %v, want nil", err)
	}
	if err := daemonArgs(root, []string{}); err != nil {
		t.Errorf("daemonArgs([]) = %v, want nil", err)
	}
	err := daemonArgs(root, []string{"badsub"})
	if err == nil {
		t.Fatal("daemonArgs([badsub]) = nil, want an error")
	}
	for _, want := range []string{"badsub", "flags only"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("daemonArgs error does not mention %q: %v", want, err)
		}
	}

	code, _, errOut := execGuildhall(t, "--addr", ":1", "badsub")
	if code != 2 || !strings.Contains(errOut, "badsub") {
		t.Errorf("stray word: exit %d, stderr %q", code, errOut)
	}
}

func TestHelpListsSubcommands(t *testing.T) {
	code, out, _ := execGuildhall(t, "--help")
	if code != 0 {
		t.Fatalf("guildhall --help: exit %d", code)
	}
	for _, want := range []string{
		"catalog",
		"token",
		"member",
		"gift",
		"box",
		"sweep",
		"leaderboard",
		"guild",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("help does not mention %q:\n%s", want, out)
		}
	}
	code, out, _ = execGuildhall(t, "catalog", "--help")
	if code != 0 || !strings.Contains(out, "keygen") {
		t.Errorf("catalog help lacks keygen: exit %d\n%s", code, out)
	}
	code, out, _ = execGuildhall(t, "member", "--help")
	if code != 0 {
		t.Fatalf("member --help: exit %d", code)
	}
	for _, want := range []string{"elevate", "list", "disable", "opt-out",
		"opt-in", "draw-cap"} {
		if !strings.Contains(out, want) {
			t.Errorf("member help does not mention %q:\n%s", want, out)
		}
	}
}
