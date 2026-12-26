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
	"strings"
	"testing"
)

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
	// Truncated mid-write (issue #364): a crashed config write hands
	// the loader a prefix of a valid document, at sampled offsets.
	// (The protocol package's every-offset guarantee covers JSON
	// frames; no such guarantee exists for YAML configs — these
	// samples are what the config corpora hold.)
	for _, cut := range []int{3, 9, 14, 21, 33, 41, 57} {
		full := "addr: hall.example:8093\nauth: false\nrate: 5\n" +
			"backup-keep: 7\nmax-tok-s: 250\nbackup-interval: 48h\n"
		if cut < len(full) {
			f.Add([]byte(full[:cut]))
		}
	}
	// Hostile sizes: integers past int64, values a float cannot hold,
	// and a value a full frame wide.
	f.Add([]byte("rate: 99999999999999999999\n"))
	f.Add([]byte("backup-keep: -9223372036854775809\n"))
	f.Add([]byte("max-tok-s: 1e999\n"))
	f.Add([]byte("addr: " + strings.Repeat("h", 1<<16) + "\n"))
	// Duplicate keys, unicode, CRLF, tabs: a hand-edited file's
	// shapes (the last key wins, but the loader must not crash
	// reaching that conclusion).
	f.Add([]byte("addr: hall.example:8093\naddr: hall.example:8094\n"))
	f.Add([]byte("addr: 雪花厅:8093\nauth: false\n"))
	f.Add([]byte("addr: hall.example:8093\r\nauth: false\r\n"))
	f.Add([]byte("\taddr: hall.example:8093\n"))
	f.Fuzz(func(t *testing.T, b []byte) {
		path := writeConfigFile(t, string(b))
		fs, _ := testFlagSet(t)
		// The refusal is a sentence, not a crash: the hall boots
		// on this file.
		_ = applyConfigFile(path, nil, fs)
	})
}
