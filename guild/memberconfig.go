// The member-side config file (issue #226).
//
// The member verbs took their settings as flags on every call: the
// hall on each invocation, the founder's member name on the mint,
// the key through the environment or a pipe. A member who settled on
// one hall repeated the same flags forever. This file adds the other
// road: the config at $XDG_CONFIG_HOME/guild/config.yaml (default
// ~/.config/guild/config.yaml) carries the stable settings once —
// the hall URL, the founder's default member name, and the path of
// the file holding the member token — so the verbs run with no flags.
//
// --config <path> names another file, the same shape #193 gave the
// daemon. Precedence is one rule: an explicitly set flag wins over
// the file, the file wins over the environment and the built-in
// default. No file, no change: the dev loop keeps working.
//
// Secrets stay paths. tokenfile names a file that holds the member
// key; the key itself never enters this file. #157's "never stored"
// discipline amends to name the path: the key may live on disk in
// its own 0600 file, and this one may sit beside it, world-readable
// is fine.
//
// The keys are lowercase, never camelCase: hall, member, tokenfile. A
// key the file does not know is refused by name, the daemon's rule
// (#193); a camelCase spelling gets the lowercase hint.
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// memberConfig is the parsed file. An empty field is unset; the
// overlay writes only the flags a value is actually set for.
type memberConfig struct {
	hall      string
	member    string
	tokenfile string
}

// applyMemberConfig is the member verbs' whole overlay: it reads the
// config file and writes its hall and member into the flags the
// command line left alone. The returned config carries the tokenfile
// for the key resolution. Exit 2 with a printed error when the file
// refuses.
func applyMemberConfig(fs *flag.FlagSet) (*memberConfig, int) {
	return overlayMemberConfig(fs, explicitFlags(fs), "hall")
}

// explicitFlags records which flags the command line set, the
// overlay's "an explicitly set flag wins" rule.
func explicitFlags(fs *flag.FlagSet) map[string]bool {
	explicit := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { explicit[f.Name] = true })
	return explicit
}

// overlayMemberConfig writes the file's hall into hallFlag (the
// member verbs' --hall; `guild status` names it --guildhall) and its
// member into --member, both skipped when the command line set the
// flag. explicit carries the set flags; the catalog verbs' two-pass
// parse merges its two passes' sets before calling here.
func overlayMemberConfig(
	fs *flag.FlagSet, explicit map[string]bool, hallFlag string,
) (*memberConfig, int) {
	cfg, err := loadMemberConfig(fs, explicit)
	if err == nil && cfg.hall != "" && !explicit[hallFlag] {
		err = fs.Set(hallFlag, cfg.hall)
	}
	if err == nil {
		member := fs.Lookup("member")
		if member != nil && cfg.member != "" && !explicit["member"] {
			err = fs.Set("member", cfg.member)
		}
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "guild: %s: %v\n",
			strings.TrimPrefix(fs.Name(), "guild "), err)
		return nil, 2
	}
	return cfg, 0
}

// loadMemberConfig reads the file the --config flag names, else the
// XDG default. A missing default file is the empty config, the
// no-change path; a missing explicit file refuses, the operator
// asked for that file. An explicitly set but empty path refuses too:
// `--config "$UNSET_VAR"` is a shell bug, not a request for the
// default file.
func loadMemberConfig(
	fs *flag.FlagSet, explicit map[string]bool,
) (*memberConfig, error) {
	path := ""
	if f := fs.Lookup("config"); f != nil {
		path = f.Value.String()
	}
	if path == "" {
		if explicit["config"] {
			return nil, fmt.Errorf(
				"--config names no file: the flag is set but empty; " +
					"name a file, or unset the flag for the XDG default",
			)
		}
		path = defaultMemberConfigPath()
	}
	if path == "" {
		return &memberConfig{}, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) && !explicit["config"] {
			return &memberConfig{}, nil
		}
		return nil, fmt.Errorf("reading config %s: %w", path, err)
	}
	return parseMemberConfig(data, path)
}

// parseMemberConfig parses the file's bytes into the config. A key
// the member config does not carry is refused by name, and a value
// that is a list or a block refuses as one; the keys visit in sorted
// order, so a file with two faults reports the same one every run.
func parseMemberConfig(data []byte, path string) (*memberConfig, error) {
	var nodes map[string]yaml.Node
	if err := yaml.Unmarshal(data, &nodes); err != nil {
		return nil, fmt.Errorf("parsing config %s: %w", path, err)
	}
	if nodes == nil {
		nodes = map[string]yaml.Node{}
	}
	cfg := &memberConfig{}
	keys := make([]string, 0, len(nodes))
	for key := range nodes {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		node := nodes[key]
		if !knownMemberConfigKey(key) {
			return nil, unknownMemberConfigKey(key, path)
		}
		if node.Kind != yaml.ScalarNode {
			return nil, fmt.Errorf("config %s: key %q: expected a "+
				"single value, not a list or a block", path, key)
		}
		switch key {
		case "hall":
			cfg.hall = node.Value
		case "member":
			cfg.member = node.Value
		case "tokenfile":
			cfg.tokenfile = node.Value
		}
	}
	return cfg, nil
}

// knownMemberConfigKey reports whether the file carries the key.
func knownMemberConfigKey(key string) bool {
	switch key {
	case "hall", "member", "tokenfile":
		return true
	}
	return false
}

// unknownMemberConfigKey refuses a key the member config does not
// carry by name — the daemon's rule (#193) — and hints the lowercase
// shape when the spelling went camelCase.
func unknownMemberConfigKey(key, path string) error {
	if strings.ContainsAny(key, "ABCDEFGHIJKLMNOPQRSTUVWXYZ") {
		return fmt.Errorf("config %s: key %q: the member config's keys "+
			"are lowercase: hall, member, tokenfile", path, key)
	}
	return fmt.Errorf("config %s: unknown key %q — the member config's "+
		"keys are hall, member, tokenfile", path, key)
}

// defaultMemberConfigPath is the XDG default: $XDG_CONFIG_HOME, else
// ~/.config, with the guild's file beneath. An empty string means no
// config directory resolves and there is no default file to read.
func defaultMemberConfigPath() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "guild", "config.yaml")
}

// seedConfigPath carries the first pass's --config into the second
// pass's flag set (#226), so a path named before the pair is not
// lost when the second pass builds its own set. The second pass's
// own --config, parsed after the seed, still wins.
func seedConfigPath(from, to *flag.FlagSet) {
	v := from.Lookup("config")
	if v != nil && v.Value.String() != "" {
		_ = to.Set("config", v.Value.String())
	}
}

// overlayMergedConfig is the two-pass verbs' overlay (#226): the
// file fills the hall flag when neither pass set it. The catalog
// verbs' pair-behind-flags parse counts a --hall from either pass
// as set, so the two passes' explicit sets merge here.
func overlayMergedConfig(
	fs *flag.FlagSet, firstPass map[string]bool,
) (*memberConfig, int) {
	explicit := explicitFlags(fs)
	for k := range firstPass {
		explicit[k] = true
	}
	return overlayMemberConfig(fs, explicit, "hall")
}
