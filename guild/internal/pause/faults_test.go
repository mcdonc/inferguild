package pause_test

import (
	"testing"

	"github.com/mcdonc/inferguild/guild/internal/pause"
)

func TestKindStringUnknown(t *testing.T) {
	if got := pause.Kind(99).String(); got != "unknown" {
		t.Fatalf("unknown kind: %q", got)
	}
	if got := pause.KindActive.String(); got != "active" {
		t.Fatalf("active kind: %q", got)
	}
	if got := pause.KindManual.String(); got != "manual" {
		t.Fatalf("manual kind: %q", got)
	}
}
