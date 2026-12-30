package engine

import (
	"context"
	"testing"

	"github.com/mcdonc/inferguild/guild/internal/gpu"
)

// alwaysOKVerifier claims every model verified.
type alwaysOKVerifier struct{}

func (alwaysOKVerifier) Verified(model string) (string, string, bool) {
	return "sha256:stub", "t1", true
}
func (alwaysOKVerifier) Generation() uint64                { return 1 }
func (alwaysOKVerifier) Wait(context.Context, uint64) bool { return true }

// A model the verifier blesses but the endpoints do not carry
// resolves to nothing: the advertisement and the router agree that
// the model is not here.
func TestEngineURLVerifiedButUnrouted(t *testing.T) {
	s := New(Config{
		Identity: "mock-engine b0",
		URL:      "http://127.0.0.1:1",
		Models:   []ModelSpec{{ID: "x"}},
		GPUProbe: gpu.OS,
		Verifier: alwaysOKVerifier{},
	})
	if baseURL, ok := s.EngineURL("m"); ok || baseURL != "" {
		t.Fatalf("EngineURL = %q %v, want nothing", baseURL, ok)
	}
}
