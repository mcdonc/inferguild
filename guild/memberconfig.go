// The member-side config file (issue #226).
//
// The member verbs took their settings as flags on every call: the
// hall on each invocation, the key through the environment or a
// pipe. A member who settled on one hall repeated the same flags
// forever. This file adds the other road: the config at
// $XDG_CONFIG_HOME/guild/config.yaml (default
// ~/.config/guild/config.yaml) carries the stable settings once —
// the hall URL and the member key, inline or by the path of the file
// holding it — so the verbs run with no flags.
//
// --config <path> names another file, the same shape #193 gave the
// daemon. Precedence is one rule: an explicitly set flag wins over
// the file, the file wins over the environment and the built-in
// default. No file, no change: the dev loop keeps working.
//
// The key may ride inline (#330). tokenfile names a file that holds
// the member key; token carries the key itself, so the config is the
// one file. #157's "never stored" discipline amends again to name the
// permissions: a config that carries the key belongs at 0600, and the
// loader warns when it reads one that is not owner-only.
// tokenfile keeps the key out of this file; both roads stay open.
//
// The keys are lowercase, never camelCase: hall, token, tokenfile. A
// key the file does not know is refused by name, the daemon's rule
// (#193); a camelCase spelling gets the lowercase hint.
package main

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"gopkg.in/yaml.v3"
)

// memberConfig is the parsed file. An empty field is unset; the
// overlay writes only the flags a value is actually set for.
type memberConfig struct {
	hall      string
	token     string
	tokenfile string
}

// applyMemberConfig is the member verbs' whole overlay: it reads the
// config file and writes its hall into the flag the command line
// left alone. The returned config carries the key's fields (token,
// tokenfile) for the key resolution. Exit 2 with a printed error when
// the file refuses.
func applyMemberConfig(
	log *slog.Logger, cmd *cobra.Command,
) (*memberConfig, int) {
	return overlayMemberConfig(log, cmd, explicitFlags(cmd), "hall")
}

// explicitFlags records which flags the command line set, the
// overlay's "an explicitly set flag wins" rule.
func explicitFlags(cmd *cobra.Command) map[string]bool {
	explicit := map[string]bool{}
	cmd.Flags().Visit(func(f *pflag.Flag) { explicit[f.Name] = true })
	return explicit
}

// overlayMemberConfig writes the file's hall into hallFlag (the
// member verbs' --hall; `guild status` names it --guildhall),
// skipped when the command line set the flag. explicit carries the
// set flags. A load note reaches stderr as plain wrapped lines,
// never as a log record (#356).
func overlayMemberConfig(
	log *slog.Logger, cmd *cobra.Command,
	explicit map[string]bool, hallFlag string,
) (*memberConfig, int) {
	cfg, note, err := loadMemberConfig(cmd, explicit)
	if note != "" {
		plainStderr(strings.Split(note, "\n")...)
	}
	if err == nil && cfg.hall != "" && !explicit[hallFlag] {
		err = cmd.Flags().Set(hallFlag, cfg.hall)
	}
	if err != nil {
		log.Error("guild: the member config", "verb",
			strings.TrimPrefix(cmd.CommandPath(), "guild "), "err", err)
		return nil, 2
	}
	return cfg, 0
}

// loadMemberConfig reads the file the --config flag names, else the
// XDG default. A missing default file is the empty config, the
// no-change path; a missing explicit file refuses, the operator
// asked for that file. An explicitly set but empty path refuses too:
// `--config "$UNSET_VAR"` is a shell bug, not a request for the
// default file. The middle return is a warning note, empty unless the
// default file is missing while a config sits at the documented path,
// or the read file carries the token inline while it is not
// owner-only (#330); the caller surfaces it and keeps loading. It is
// never a refusal, an explicit $XDG_CONFIG_HOME is the member's
// choice (#324).
func loadMemberConfig(
	cmd *cobra.Command, explicit map[string]bool,
) (*memberConfig, string, error) {
	path := ""
	if f := cmd.Flags().Lookup("config"); f != nil {
		path = f.Value.String()
	}
	if path == "" {
		if explicit["config"] {
			return nil, "", fmt.Errorf(
				"--config names no file: the flag is set but empty; " +
					"name a file, or unset the flag for the XDG default",
			)
		}
		path = defaultMemberConfigPath()
	}
	if path == "" {
		return &memberConfig{}, "", nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) && !explicit["config"] {
			return &memberConfig{}, misplacedConfigNote(path), nil
		}
		return nil, "", fmt.Errorf("reading config %s: %w", path, err)
	}
	cfg, err := parseMemberConfig(data, path)
	if err != nil {
		return nil, "", err
	}
	return cfg, looseTokenNote(cfg, path), nil
}

// looseTokenNote reports the leak the inline key can make (#330): the
// config carries the member token, and the file is not owner-only.
// The note carries the problem and the fix as two lines, each wrapped
// to 80 columns by the emitter (#356), and it names the file and the
// fix, never the key. A config without the inline token is fine
// world-readable — the #226 shape — so the note is empty without a
// secret to expose.
func looseTokenNote(cfg *memberConfig, path string) string {
	if cfg == nil || cfg.token == "" {
		return ""
	}
	info, err := os.Stat(path)
	if err != nil {
		return ""
	}
	if info.Mode().Perm()&0o077 == 0 {
		return ""
	}
	return fmt.Sprintf(
		"warning: %s carries the member token but is not "+
			"owner-only (mode %04o).\n"+
			"fix: chmod 600 %s",
		path, info.Mode().Perm(), path,
	)
}

// parseMemberConfig parses the file's bytes into the config. A key
// the member config does not carry is refused by name, and a value
// that is a list or a block refuses as one; the token's value is
// trimmed, and a blank one is unset (#330's edge: never an empty key
// on the wire); the keys visit in sorted order, so a file with two
// faults reports the same one every run.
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
		case "token":
			cfg.token = strings.TrimSpace(node.Value)
		case "tokenfile":
			cfg.tokenfile = node.Value
		}
	}
	return cfg, nil
}

// knownMemberConfigKey reports whether the file carries the key.
func knownMemberConfigKey(key string) bool {
	switch key {
	case "hall", "token", "tokenfile":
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
			"are lowercase: hall, token, tokenfile", path, key)
	}
	return fmt.Errorf("config %s: unknown key %q — the member config's "+
		"keys are hall, token, tokenfile", path, key)
}

// defaultMemberConfigPath resolves the default file: $XDG_CONFIG_HOME
// when it is set, else ~/.config, with the guild's file beneath. These
// are the two locations JOINING.md names, on every platform. The
// resolution is spelled out rather than left to os.UserConfigDir: that
// helper's platform convention picks ~/Library/Application Support on
// macOS, a location the docs never promised, so a member's
// ~/.config/guild/config.yaml went unread there (#324). An empty
// string means no config directory resolves and there is no default
// file to read.
func defaultMemberConfigPath() string {
	if dir := os.Getenv("XDG_CONFIG_HOME"); dir != "" {
		return filepath.Join(dir, "guild", "config.yaml")
	}
	return documentedMemberConfigPath()
}

// documentedMemberConfigPath is the location JOINING.md promises when
// $XDG_CONFIG_HOME is not set: ~/.config/guild/config.yaml.
func documentedMemberConfigPath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".config", "guild", "config.yaml")
}

// misplacedConfigNote reports the miss the docs never allowed: the
// resolved default holds no file, yet a config sits at the location
// JOINING.md documents and the resolved path is not that one. The
// member's file is there and was not read, so the load says so. The
// note carries the problem and the fix as plain lines (#356). It is
// a warning, never a refusal: an explicit $XDG_CONFIG_HOME is the
// member's choice to make, and the empty config is what the spec
// promises when that directory holds no file (#324). Empty string when
// there is nothing to report.
func misplacedConfigNote(resolved string) string {
	doc := documentedMemberConfigPath()
	if doc == "" || doc == resolved {
		return ""
	}
	info, err := os.Stat(doc)
	if err != nil || !info.Mode().IsRegular() {
		return ""
	}
	return fmt.Sprintf(
		"warning: a member config exists at %s but was not read.\n"+
			"warning: the default resolves to %s, which holds no "+
			"config.\n"+
			"fix: move the file to %s to have it used",
		doc, resolved, resolved,
	)
}
