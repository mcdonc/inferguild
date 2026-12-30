package engine

// EngineURL returns the base URL serving model: the model→URL map's
// answer (#81 — the model's own URL, else the shared one). False
// means
// the model is not configured. Health is deliberately not
// consulted: routing already happened against the advertised
// capacity, and a job on a dead engine fails its own stream
// honestly — a second gate here would only race the probe.
//
// The job runner is the caller (daemon/internal/jobs): it resolves
// each job.start's model to the engine that serves it.
func (s *Supervisor) EngineURL(model string) (string, bool) {
	// The verification gate (#43, §4): no guild-routed job reaches an
	// engine for a model the signed catalog does not vouch for — the
	// resolution gate is the last one behind the advertisement and
	// the spawn, and the one that matters if a catalog update refuses
	// a model that is still loaded (its process stays until a pause
	// or shutdown — dynamic unload is phase 1 — but it serves no new
	// guild traffic).
	if s.cfg.Verifier == nil {
		// fail-closed: no verifier, no service (Run's validate refuses this config;
		// the defensive floor)
		return "", false
	}
	if _, _, ok := s.cfg.Verifier.Verified(model); !ok {
		return "", false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, ep := range s.endpoints {
		for _, m := range ep.models {
			if m.ID == model {
				return ep.baseURL, true
			}
		}
	}
	return "", false
}

// EngineKey returns the credential the engine serving model demands
// (#153), or "" for none. It walks the same resolved map EngineURL
// does and is gated the same way: an unverified model has no endpoint
// and no credential. The job and challenge runners stamp a non-empty
// answer as the engine request's Authorization header; the key never
// goes anywhere else.
func (s *Supervisor) EngineKey(model string) string {
	if s.cfg.Verifier == nil {
		// fail-closed: no verifier, no credential (the defensive
		// floor; Run's validate refuses a config without one).
		return ""
	}
	if _, _, ok := s.cfg.Verifier.Verified(model); !ok {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, ep := range s.endpoints {
		for _, m := range ep.models {
			if m.ID == model {
				return m.APIKey
			}
		}
	}
	return ""
}
