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

func (s *Supervisor) effectiveEngineVersion(ctx context.Context) string {
	s.mu.Lock()
	current := s.engineVersion
	s.mu.Unlock()
	for _, ep := range s.endpoints {
		if v, ok := s.probeEngineVersion(ctx, ep.baseURL, ep.apiKey); ok {
			return v
		}
	}
	return current
}

func (s *Supervisor) probeEngineVersion(
	ctx context.Context,
	baseURL, apiKey string,
) (string, bool) {
	var body struct {
		Version string `json:"version"`
	}
	url := strings.TrimRight(baseURL, "/") + "/version"
	if err := s.getJSON(ctx, http.MethodGet, url, apiKey, &body); err != nil ||
		body.Version == "" {
		return "", false
	}
	return body.Version, true
}
