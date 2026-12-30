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
	"slices"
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

func applyMemberConfig(
	log *slog.Logger, cmd *cobra.Command,
) (*memberConfig, int) {
	return overlayMemberConfig(log, cmd, explicitFlags(cmd), "hall")
}

func explicitFlags(cmd *cobra.Command) map[string]bool {
	explicit := map[string]bool{}
	cmd.Flags().Visit(func(f *pflag.Flag) { explicit[f.Name] = true })
	return explicit
}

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
	slices.Sort(keys)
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

func knownMemberConfigKey(key string) bool {
	switch key {
	case "hall", "token", "tokenfile":
		return true
	}
	return false
}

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

func documentedMemberConfigPath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".config", "guild", "config.yaml")
}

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
