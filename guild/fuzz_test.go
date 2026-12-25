package main

// Fuzz targets for the daemon's local config files (issue #291).
// The member config and the engine config are parsed on the
// member's own machine, but they are still files — hand-edited,
// shipped, and miswritten — and a parse panic there takes the verb
// down with a stack trace instead of a sentence. Both targets pin
// the same contract: a file is loaded or refused by name, never
// crashes. The dev engine config seeds from testdata.

import (
	"os"
	"path/filepath"
	"testing"
)

// FuzzMemberConfig feeds the member config parser ($XDG_CONFIG_HOME/
// guild/config.yaml's loader). A file the member config does not
// carry is refused by name; a value that is a list or a block
// refuses as one; everything else either parses or fails as YAML.
func FuzzMemberConfig(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte("null\n"))
	f.Add([]byte("hall: http://127.0.0.1:8093\n"))
	f.Add([]byte("tokenfile: /home/member/.config/guild/token\n"))
	f.Add([]byte("token: mt_fuzz_seed\n"))
	f.Add([]byte("token: \"   \"\n"))
	f.Add([]byte("token:\n"))
	f.Add([]byte("hall: http://127.0.0.1:8093\n" +
		"tokenfile: /home/member/.config/guild/token\n"))
	f.Add([]byte("bogus: 1\n"))
	f.Add([]byte("tokenFile: /home/member/.config/guild/token\n"))
	f.Add([]byte("hall:\n  - http://127.0.0.1:8093\n  - http://[::1]:8093\n"))
	f.Add([]byte("hall:\n  nested: 1\n"))
	f.Add([]byte("- a\n- b\n"))
	f.Add([]byte("hall: [unclosed\n"))
	f.Add([]byte("hall:\t\"tab\tindented\"\n"))
	f.Fuzz(func(t *testing.T, b []byte) {
		cfg, err := parseMemberConfig(b, "fuzz.yaml")
		if err != nil {
			if cfg != nil {
				t.Fatalf("parseMemberConfig(%q) refused and returned a config",
					b)
			}
			return
		}
		if cfg == nil {
			t.Fatalf("parseMemberConfig(%q) accepted with no config", b)
		}
	})
}

// FuzzEngineConfig feeds the engine config loader: the JSON parse
// plus the startup sanity checks — identity, urls, the local-host
// rule, the model list. The checks are the daemon's boot gate, so a
// hostile file must be refused by name, never crash. The local-host
// rule judges addresses, not DNS: no lookup leaves the process.
func FuzzEngineConfig(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte(`null`))
	f.Add([]byte(`{}`))
	f.Add([]byte(`{"identity":"mock-engine b0",` +
		`"url":"http://127.0.0.1:8081","parallel":2,` +
		`"models":[{"id":"mock-8b-q4","container":"gguf","path":"dev/weights",` +
		`"quant":"q4_0","context":8192}]}`))
	f.Add([]byte(`{"url":"http://127.0.0.1:8081",` +
		`"models":[{"id":"m","container":"gguf","path":"p","quant":"q",` +
		`"context":1}]}`))
	f.Add([]byte(`{"identity":"e b0","url":"http://example.com:8081",` +
		`"models":[{"id":"m","container":"gguf","path":"p","quant":"q",` +
		`"context":1}]}`))
	f.Add([]byte(`{"identity":"e b0","url":"not a url",` +
		`"models":[]}`))
	f.Add([]byte(`{"identity":"e b0","url":"http://127.0.0.1:8081",` +
		`"parallel":0,"models":[]}`))
	f.Add([]byte(`[1,2]`))
	f.Add([]byte(`{"identity":`))
	f.Fuzz(func(t *testing.T, b []byte) {
		path := filepath.Join(t.TempDir(), "engine.json")
		if err := os.WriteFile(path, b, 0o600); err != nil {
			t.Fatalf("writing engine config: %v", err)
		}
		// The refusal is a sentence, not a crash: the daemon
		// boots on this file.
		_, _ = loadEngineConfig(path, "")
	})
}
