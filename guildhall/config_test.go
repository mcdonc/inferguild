package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/pflag"
)

func writeConfigFile(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("writing config: %v", err)
	}
	return path
}

type testValues struct {
	addr           *string
	auth           *bool
	rate           *int64
	backupKeep     *int
	maxTokS        *float64
	backupInterval *time.Duration
	founder        *string
}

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

func TestResolveConfigFlagOverridesFile(t *testing.T) {
	fs, v := testFlagSet(t)
	*v.addr = "flag.example:1234"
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
			body: "nosuchkey: typo\n",
			want: "nosuchkey",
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
