package engine

// EngineURL returns the base URL serving model: the configured URL
// in dev (one engine, its one model), the child's 127.0.0.1 port in
// spawn mode — one endpoint is one process, so per-model resolution
// stays honest. False means the model is not configured. Health is
// deliberately not consulted: routing already happened against the
// advertised capacity, and a job on a dead engine fails its own
// stream honestly — a second gate here would only race the probe.
//
// The job runner is the caller (beadle/internal/jobs): it resolves
// each job.start's model to the engine that serves it.
func (s *Supervisor) EngineURL(model string) (string, bool) {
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
