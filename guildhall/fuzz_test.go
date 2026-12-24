package main

// Fuzz target for the hall's config file (issue #291). The hall
// boots from --config <path>: a YAML document whose keys are the
// flag names, each value handed to the flag's own parser. The file
// is operator input — rendered by the flake's module, written by
// hand — and a boot panic on a hostile document is a crash the
// operator cannot read. The contract: a document is applied or
// refused by key, never crashes. The flag set stands in for the
// hall's, the way config_test.go's does.

import (
	"testing"
)

// FuzzConfigFile feeds arbitrary YAML documents through the config
// overlay: the YAML parse, the key check, the value-shape check,
// and the flag parser's own value parse, across the value shapes
// the hall's settings take.
func FuzzConfigFile(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte("null\n"))
	f.Add([]byte("addr: hall.example:8093\nauth: false\nrate: 5\n" +
		"backup-keep: 7\nmax-tok-s: 250\nbackup-interval: 48h\n"))
	f.Add([]byte("unknown-key: 1\n"))
	f.Add([]byte("addr:\n  - hall.example:8093\n"))
	f.Add([]byte("addr:\n  nested: 1\n"))
	f.Add([]byte("rate: not-a-number\n"))
	f.Add([]byte("backup-interval: not-a-duration\n"))
	f.Add([]byte("auth: maybe\n"))
	f.Add([]byte("- a\n- b\n"))
	f.Add([]byte("addr: [unclosed\n"))
	f.Fuzz(func(t *testing.T, b []byte) {
		path := writeConfigFile(t, string(b))
		fs, _ := testFlagSet(t)
		// The refusal is a sentence, not a crash: the hall boots
		// on this file.
		_ = applyConfigFile(path, nil, fs)
	})
}
