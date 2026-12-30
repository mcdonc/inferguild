// The hall's settings from a YAML config file (issue #193).
//
// The guildhall boots from its flag line, and the NixOS module
// renders every setting into that line. This file adds the other
// road: --config <path> names a YAML document that carries the same
// settings, so the flake's module (or an operator's own config
// management, or a hand-written file) can supply the hall's whole
// configuration through one flag instead of thirty.
//
// The surface is the portable one. The hall reads the file the same
// way on every host; the flake's module is one producer of it, not
// its owner. A non-NixOS hall writes the same document by hand, the
// way `guild serve` reads the engine's config on whatever machine the
// member runs.
//
// Precedence is one rule: an explicitly set flag wins over the file,
// the file wins over the default. The file's keys are the flag names,
// and each value is handed to the flag's own parser, so a setting
// reads the same in the file as it would on the command line — a
// cadence is 24h in both, a rate is a whole number in both. The
// validation rules then run on the resolved values wherever they came
// from, so a misconfigured hall still fails the boot loudly and names
// the offending key.
//
// Secrets stay out. The file carries paths — the token store, the
// member tokens, the API keys, the catalog's key — never secret
// material; those keep their own 0600 files and hash-only discipline
// (#53, #133). The config file may live beside them, world-readable
// is fine.
package main

import (
	"fmt"
	"os"
	"slices"

	"github.com/spf13/pflag"
	"gopkg.in/yaml.v3"
)

func loadConfigNodes(path string) (map[string]yaml.Node, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading config %s: %w", path, err)
	}
	var nodes map[string]yaml.Node
	if err := yaml.Unmarshal(data, &nodes); err != nil {
		return nil, fmt.Errorf("parsing config %s: %w", path, err)
	}
	if nodes == nil {
		nodes = map[string]yaml.Node{}
	}
	return nodes, nil
}

func resolveConfig(
	path string,
	explicit map[string]bool,
	fs *pflag.FlagSet,
) error {
	if path == "" {
		return nil
	}
	return applyConfigFile(path, explicit, fs)
}

func applyConfigFile(
	path string,
	explicit map[string]bool,
	fs *pflag.FlagSet,
) error {
	nodes, err := loadConfigNodes(path)
	if err != nil {
		return err
	}
	keys := make([]string, 0, len(nodes))
	for key := range nodes {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	for _, key := range keys {
		if explicit[key] {
			continue
		}
		node := nodes[key]
		if fs.Lookup(key) == nil {
			return fmt.Errorf(
				"unknown key %q — 'guildhall --help' lists the settings",
				key,
			)
		}
		if node.Kind != yaml.ScalarNode {
			return fmt.Errorf(
				"key %q: expected a single value, not a list or a block",
				key,
			)
		}
		if err := fs.Set(key, node.Value); err != nil {
			return fmt.Errorf(
				"key %q: %q is not a valid value for this setting",
				key, node.Value,
			)
		}
	}
	return nil
}
