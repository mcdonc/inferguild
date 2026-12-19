// The engine's declared identity (#83): the family and mode the
// advertisement carries, and the attach engine's self-reported
// version. This file holds the version probe; engine.go holds the
// config-derived facts and Capacity's assembly of them.

package engine

import (
	"context"
	"net/http"
	"strings"
)

// effectiveEngineVersion is this probe's engine.version (#83):
// attach mode re-reads the engine's own answer every probe — the
// member owns the engine and may restart it at a different version
// between heartbeats — and falls back to the config label's half
// when the engine offers none. With the map (#81) the first
// endpoint that answers labels the ad, deterministic in endpoint
// order — the device rule's shape. Spawn mode keeps the config
// fact: the pinned bundle's build is never a runtime measurement.
func (s *Supervisor) effectiveEngineVersion(ctx context.Context) string {
	s.mu.Lock()
	current := s.engineVersion
	s.mu.Unlock()
	if !s.cfg.attach() {
		return current
	}
	for _, ep := range s.endpoints {
		if v, ok := s.probeEngineVersion(ctx, ep.baseURL); ok {
			return v
		}
	}
	return current
}

// probeEngineVersion asks the attach engine at baseURL what it is
// (#83): GET /version — vLLM's self-report shape ("version":
// "0.8.5"); an engine that speaks no such endpoint reports nothing
// about itself. A missing or unreadable answer is not a health
// problem: the advertisement falls back to the config label's
// version half.
func (s *Supervisor) probeEngineVersion(
	ctx context.Context,
	baseURL string,
) (string, bool) {
	var body struct {
		Version string `json:"version"`
	}
	url := strings.TrimRight(baseURL, "/") + "/version"
	if err := s.getJSON(ctx, http.MethodGet, url, &body); err != nil ||
		body.Version == "" {
		return "", false
	}
	return body.Version, true
}
