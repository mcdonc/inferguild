package engine

import (
	"strings"
	"testing"

	"github.com/mcdonc/inferguild/beadle/internal/gpu"
)

// TestValidateRefusesDiskWriteFlags pins the argv-side RAM-only guard
// (#23): an engine config that points the engine at disk is refused
// before anything spawns — an engine log file, or a slot-save path
// (the KV cache is prompt-derived content). Bare and =value forms,
// in the configured leading arguments or any model's own Args.
func TestValidateRefusesDiskWriteFlags(t *testing.T) {
	base := func() Config {
		return Config{
			Identity: "mock-engine b0",
			Command:  []string{"/path/llama-server", "--host", "127.0.0.1"},
			// required since #21; the label is not this test's concern
			GPUProbe: gpu.OS,
			// required since #43; the gate is not this test's concern
			Verifier: stubGate{},
			Models: []ModelSpec{{
				ID: "mock-8b-q4", Path: "mock-8b-q4.gguf", Port: 8081, Parallel: 2,
			}},
		}
	}
	for _, tc := range []struct {
		name   string
		flag   string
		mutate func(*Config)
	}{
		{"leading arguments, log-file bare", "--log-file", func(c *Config) {
			c.Command = append(c.Command, "--log-file")
		}},
		{"leading arguments, log-file =value", "--log-file", func(c *Config) {
			c.Command = append(c.Command, "--log-file=/tmp/engine.log")
		}},
		{"leading arguments, slot-save bare", "--slot-save-path", func(c *Config) {
			c.Command = append(c.Command, "--slot-save-path")
		}},
		{"model args, log-file bare", "--log-file", func(c *Config) {
			c.Models[0].Args = []string{"--log-file"}
		}},
		{"model args, log-file =value", "--log-file", func(c *Config) {
			c.Models[0].Args = []string{"--log-file=/tmp/engine.log"}
		}},
		{"model args, slot-save bare", "--slot-save-path", func(c *Config) {
			c.Models[0].Args = []string{"--slot-save-path"}
		}},
		{"model args, slot-save =value", "--slot-save-path", func(c *Config) {
			c.Models[0].Args = []string{"--slot-save-path=/tmp/slots"}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := base()
			tc.mutate(&cfg)
			err := cfg.validate()
			if err == nil {
				t.Fatal("config with a disk-writing engine flag validated")
			}
			if !strings.Contains(err.Error(), tc.flag) ||
				!strings.Contains(err.Error(), "RAM-only") {
				t.Errorf(
					"error does not name the flag and the discipline: %v",
					err,
				)
			}
		})
	}

	// The clean config still passes: the guard refuses the known
	// disk-writing switches, not engine flags in general
	// (--log-disable is the one the beadle itself adds).
	cfg := base()
	if err := cfg.validate(); err != nil {
		t.Errorf("clean spawn config rejected: %v", err)
	}
	cfg.Models[0].Args = []string{"--ctx-size", "4096"}
	if err := cfg.validate(); err != nil {
		t.Errorf("ordinary model args rejected: %v", err)
	}
}
