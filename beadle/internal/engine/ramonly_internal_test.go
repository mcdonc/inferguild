package engine

import (
	"strings"
	"testing"
)

// TestValidateRefusesEngineLogFile pins the argv-side RAM-only guard
// (#23): an engine config that points the engine's own logging at a
// file is refused before anything spawns — bare or =value form, in
// the configured leading arguments or any model's own Args. An
// engine log file is disk state the member did not sanction.
func TestValidateRefusesEngineLogFile(t *testing.T) {
	base := func() Config {
		return Config{
			Identity: "mock-engine b0",
			Command:  []string{"/path/llama-server", "--host", "127.0.0.1"},
			Models: []ModelSpec{{
				ID: "mock-8b-q4", Path: "mock-8b-q4.gguf", Port: 8081, Parallel: 2,
			}},
		}
	}
	for name, mutate := range map[string]func(*Config){
		"leading arguments, bare":   func(c *Config) { c.Command = append(c.Command, "--log-file") },
		"leading arguments, =value": func(c *Config) { c.Command = append(c.Command, "--log-file=/tmp/engine.log") },
		"model args, bare":          func(c *Config) { c.Models[0].Args = []string{"--log-file"} },
		"model args, =value":        func(c *Config) { c.Models[0].Args = []string{"--log-file=/tmp/engine.log"} },
	} {
		t.Run(name, func(t *testing.T) {
			cfg := base()
			mutate(&cfg)
			err := cfg.validate()
			if err == nil {
				t.Fatal("config with --log-file validated")
			}
			if !strings.Contains(err.Error(), "--log-file") || !strings.Contains(err.Error(), "RAM-only") {
				t.Errorf("error does not name the flag and the discipline: %v", err)
			}
		})
	}

	// The clean config still passes: the guard refuses one flag, not
	// engine logging flags in general (--log-disable is the one the
	// beadle itself adds).
	cfg := base()
	if err := cfg.validate(); err != nil {
		t.Errorf("clean spawn config rejected: %v", err)
	}
	cfg.Models[0].Args = []string{"--ctx-size", "4096"}
	if err := cfg.validate(); err != nil {
		t.Errorf("ordinary model args rejected: %v", err)
	}
}
