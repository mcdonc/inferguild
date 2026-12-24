package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/pflag"
)

// writeConfigFile drops a config document in a temp dir and returns
// its path. The tests resolve against it the way the daemon would:
// --config names it, and the overlay fills the slots the command line
// did not.
func writeConfigFile(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("writing config: %v", err)
	}
	return path
}

// testValues are the resolved-value pointers a test flag set hands
// back, so a test can read what the overlay wrote.
type testValues struct {
	addr           *string
	auth           *bool
	rate           *int64
	backupKeep     *int
	maxTokS        *float64
	backupInterval *time.Duration
	founder        *string
}

// testFlagSet builds a flag set carrying one flag per value shape the
// daemon uses — string, bool, whole number, float, duration — so the
// overlay's behavior is exercised across the types its settings
// actually take. The overlay is flag-agnostic: it walks the document's
// keys and hands each to its flag's parser, so these stand in for
// the hall's thirty-six.
func testFlagSet(t *testing.T) (*pflag.FlagSet, *testValues) {
	t.Helper()
	fs := pflag.NewFlagSet("guildhall-test", pflag.ContinueOnError)
	v := &testValues{}
	v.addr = fs.String("addr", "127.0.0.1:8093", "")
	v.auth = fs.Bool("auth", true, "")
	v.rate = fs.Int64("rate", 1, "")
	v.backupKeep = fs.Int("backup-keep", 14, "")
	v.maxTokS = fs.Float64("max-tok-s", 1e6, "")
	v.backupInterval = fs.Duration("backup-interval", 24*time.Hour, "")
	v.founder = fs.String("founder", "", "")
	return fs, v
}

// TestResolveConfigFlagsOnly pins the dev loop's guarantee: with no
// --config, resolveConfig is the no-op and the flag values (or the
// defaults they carry) stand exactly as before the file existed.
func TestResolveConfigFlagsOnly(t *testing.T) {
	fs, v := testFlagSet(t)
	if err := resolveConfig("", map[string]bool{}, fs); err != nil {
		t.Fatalf("resolveConfig(\"\"): %v", err)
	}
	if *v.addr != "127.0.0.1:8093" || *v.rate != 1 ||
		*v.backupInterval != 24*time.Hour || *v.auth != true {
		t.Errorf("flags-only boot changed the resolved values: %+v", v)
	}
}

// TestResolveConfigFileOnly pins the file's half of the surface: with
// no flag set on the command line, every key the document names fills
// its flag, across the value shapes.
func TestResolveConfigFileOnly(t *testing.T) {
	fs, v := testFlagSet(t)
	path := writeConfigFile(t, `
addr: hall.example:8093
auth: false
rate: 5
backup-keep: 7
max-tok-s: 250
backup-interval: 48h
`)
	if err := resolveConfig(path, map[string]bool{}, fs); err != nil {
		t.Fatalf("resolveConfig: %v", err)
	}
	if *v.addr != "hall.example:8093" {
		t.Errorf("addr = %q, want the file's", *v.addr)
	}
	if *v.auth != false {
		t.Errorf("auth = %v, want the file's false", *v.auth)
	}
	if *v.rate != 5 {
		t.Errorf("rate = %d, want 5", *v.rate)
	}
	if *v.backupKeep != 7 {
		t.Errorf("backup-keep = %d, want 7", *v.backupKeep)
	}
	if *v.maxTokS != 250 {
		t.Errorf("max-tok-s = %v, want 250", *v.maxTokS)
	}
	if *v.backupInterval != 48*time.Hour {
		t.Errorf("backup-interval = %v, want 48h", *v.backupInterval)
	}
}

// TestResolveConfigFlagOverridesFile pins the precedence's head: a
// flag set on the command line beats the file even when the file names
// the same key. A flag the command line did not set still takes the
// file's value.
func TestResolveConfigFlagOverridesFile(t *testing.T) {
	fs, v := testFlagSet(t)
	*v.addr = "flag.example:1234" // as if --addr were on the command line
	path := writeConfigFile(t, `
addr: hall.example:8093
rate: 5
`)
	explicit := map[string]bool{"addr": true}
	if err := resolveConfig(path, explicit, fs); err != nil {
		t.Fatalf("resolveConfig: %v", err)
	}
	if *v.addr != "flag.example:1234" {
		t.Errorf("addr = %q, want the flag's value to win", *v.addr)
	}
	if *v.rate != 5 {
		t.Errorf("rate = %d, want the file's value (flag not set)", *v.rate)
	}
}

// TestResolveConfigBadValuesNameTheKey pins the boot's failure shape:
// a value the flag's parser refuses, and a key the flag set does not
// know, are both refused by name — not by a line number alone.
func TestResolveConfigBadValuesNameTheKey(t *testing.T) {
	for name, tc := range map[string]struct {
		body string
		want string
	}{
		"rate is not a number": {
			body: "rate: not-a-number\n",
			want: "rate",
		},
		"cadence is not a duration": {
			body: "backup-interval: soon\n",
			want: "backup-interval",
		},
		"auth is not a boolean": {
			body: "auth: maybe\n",
			want: "auth",
		},
		"unknown key is refused": {
			body: "adress: typo\n",
			want: "adress",
		},
		"non-scalar value is refused": {
			body: "rate:\n  - 1\n  - 2\n",
			want: "rate",
		},
		"unknown key with a block value is named unknown": {
			body: "nosuchkey:\n  - 1\n",
			want: "unknown key",
		},
	} {
		t.Run(name, func(t *testing.T) {
			fs, _ := testFlagSet(t)
			path := writeConfigFile(t, tc.body)
			err := resolveConfig(path, map[string]bool{}, fs)
			if err == nil {
				t.Fatalf("want a refusal for %q, got nil", tc.body)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not name %q", err, tc.want)
			}
		})
	}
}

// TestNodeTokensYamlKey pins the renamed config key (#240) against
// the daemon's real flag set. The overlay walks keys against flag
// names, so node-tokens: resolves to the seed flag, and the old bare
// tokens: is refused by name — not silently defaulted. The synthetic
// table above never carried the token flag, so this runs against the
// surface the daemon ships.
func TestNodeTokensYamlKey(t *testing.T) {
	fs := newRootCmd().Flags()

	path := writeConfigFile(t, "node-tokens: /node-tokens.json\n")
	if err := resolveConfig(path, map[string]bool{}, fs); err != nil {
		t.Fatalf("node-tokens: key refused: %v", err)
	}
	got, _ := fs.GetString("node-tokens")
	if got != "/node-tokens.json" {
		t.Errorf("node-tokens flag = %q, want the file's value", got)
	}

	old := writeConfigFile(t, "tokens: /tokens.json\n")
	err := resolveConfig(old, map[string]bool{}, fs)
	if err == nil || !strings.Contains(err.Error(), `unknown key "tokens"`) {
		t.Errorf("tokens: key err = %v, want unknown key \"tokens\"", err)
	}
}

// TestResolveConfigMissingFileRefusesTheBoot pins that a --config
// naming no readable document is a refusal, not a silent fall back to
// flags: the operator asked for a file, and the file is not there.
func TestResolveConfigMissingFileRefusesTheBoot(t *testing.T) {
	fs, _ := testFlagSet(t)
	err := resolveConfig(
		filepath.Join(t.TempDir(), "absent.yaml"),
		map[string]bool{},
		fs,
	)
	if err == nil {
		t.Fatal("want a refusal for a missing config file, got nil")
	}
	if !strings.Contains(err.Error(), "reading config") {
		t.Errorf("error %q should say the config could not be read", err)
	}
}

// TestResolveConfigEmptyDocumentIsTheFlagBoot pins the empty document:
// a file that names no key leaves every slot at its flag or default,
// the same resolved surface the flags-only boot produces.
func TestResolveConfigEmptyDocumentIsTheFlagBoot(t *testing.T) {
	fs, v := testFlagSet(t)
	path := writeConfigFile(t, "# nothing but a comment\n")
	if err := resolveConfig(path, map[string]bool{}, fs); err != nil {
		t.Fatalf("resolveConfig: %v", err)
	}
	if *v.addr != "127.0.0.1:8093" || *v.rate != 1 {
		t.Errorf(
			"empty document changed the resolved values: addr=%q rate=%d",
			*v.addr, *v.rate,
		)
	}
}

// TestResolveConfigNonMappingDocumentRefusesTheBoot pins the shape
// of a document that is valid YAML but not a mapping: a top-level
// list or a bare scalar. The overlay walks a mapping's keys, so
// anything else is refused at the parse, not treated as empty.
func TestResolveConfigNonMappingDocumentRefusesTheBoot(t *testing.T) {
	for name, body := range map[string]string{
		"top-level list":   "- just\n- a list\n",
		"top-level scalar": "just a string\n",
	} {
		t.Run(name, func(t *testing.T) {
			fs, _ := testFlagSet(t)
			path := writeConfigFile(t, body)
			err := resolveConfig(path, map[string]bool{}, fs)
			if err == nil {
				t.Fatalf("want a refusal for %q, got nil", body)
			}
			if !strings.Contains(err.Error(), "parsing config") {
				t.Errorf("error %q should report a parse refusal", err)
			}
		})
	}
}

// TestResolveConfigDuplicateKeysRefuseTheBoot pins that a document
// repeating a key is refused at the parse, not silently resolved to
// the last value. yaml.v3 rejects duplicate keys by default, and the
// resolver lets that refusal stand.
func TestResolveConfigDuplicateKeysRefuseTheBoot(t *testing.T) {
	fs, _ := testFlagSet(t)
	path := writeConfigFile(t, "rate: 1\nrate: 2\n")
	err := resolveConfig(path, map[string]bool{}, fs)
	if err == nil {
		t.Fatal("want a refusal for duplicate keys, got nil")
	}
	if !strings.Contains(err.Error(), "parsing config") {
		t.Errorf("error %q should report a parse refusal", err)
	}
}

// TestResolveConfigQuotedScalarsRoundTrip pins the seam between the
// module's rendering and the flag parsers: the module single-quotes
// every scalar that could be misread, and the quoted form must reach
// each parser as the exact value the command line would carry. The
// quotes are YAML's; the parser sees the bare value inside.
func TestResolveConfigQuotedScalarsRoundTrip(t *testing.T) {
	fs, v := testFlagSet(t)
	path := writeConfigFile(t, `
addr: 'hall.example:8093'
auth: 'false'
rate: '5'
backup-keep: '7'
max-tok-s: '250.000000'
backup-interval: '48h'
`)
	if err := resolveConfig(path, map[string]bool{}, fs); err != nil {
		t.Fatalf("resolveConfig: %v", err)
	}
	if *v.addr != "hall.example:8093" {
		t.Errorf("addr = %q, want the quoted string", *v.addr)
	}
	if *v.auth != false {
		t.Errorf("auth = %v, want false from 'false'", *v.auth)
	}
	if *v.rate != 5 {
		t.Errorf("rate = %d, want 5 from '5'", *v.rate)
	}
	if *v.backupKeep != 7 {
		t.Errorf("backup-keep = %d, want 7 from '7'", *v.backupKeep)
	}
	if *v.maxTokS != 250 {
		t.Errorf("max-tok-s = %v, want 250", *v.maxTokS)
	}
	if *v.backupInterval != 48*time.Hour {
		t.Errorf("backup-interval = %v, want 48h", *v.backupInterval)
	}
}

// TestResolveConfigEscapedQuoteRoundTrips pins the single-quote
// escape: the module doubles a quote inside a single-quoted scalar,
// and the parser must hand the flag the value with one quote, not
// two. A founder named O'Brien survives the round trip intact.
func TestResolveConfigEscapedQuoteRoundTrips(t *testing.T) {
	fs, v := testFlagSet(t)
	path := writeConfigFile(t, "founder: 'O''Brien'\n")
	if err := resolveConfig(path, map[string]bool{}, fs); err != nil {
		t.Fatalf("resolveConfig: %v", err)
	}
	if *v.founder != "O'Brien" {
		t.Errorf("founder = %q, want O'Brien", *v.founder)
	}
}
