package engine_test

import (
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/guild/internal/engine"
	"github.com/mcdonc/inferguild/internal/testutil"
	"github.com/mcdonc/inferguild/protocol"
)

// An engine URL the request builder cannot parse: the probe fails,
// the failure is logged, and the supervisor keeps running.
func TestBadURLProbeFails(t *testing.T) {
	logBuf := &syncBuffer{}
	cfg := urlConfig("://bad")
	cfg.Log = slog.New(slog.NewTextHandler(logBuf, nil))
	s := engine.New(cfg)
	stop, _ := runSupervisor(t, s)
	defer stop()

	testutil.Poll(t, "probe failure logged", 3*time.Second, func() bool {
		return strings.Contains(logBuf.String(), "engine at")
	})
	if stateIs(s, protocol.NodeStateActive) {
		t.Error("a dead URL advertised active")
	}
}
