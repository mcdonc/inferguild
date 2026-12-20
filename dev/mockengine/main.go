// Command mockengine is the dev inner loop's engine: the stub
// llama-server (internal/mockengine) the dev daemon points at —
// the external-engine shape devenv.nix records ("an external
// engine in dev is architecturally honest"). Real engines arrive
// with the pinned-build bundles; this one exists so the supervisor,
// the advertisement, and the dial all have something true to talk
// to. Kill it under `devenv up` and the guildhall log shows the
// node flip to unhealthy: the whole supervision story in one loop.
package main

import (
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"

	"github.com/mcdonc/inferguild/internal/mockengine"
	"github.com/mcdonc/inferguild/internal/usage"
)

func main() {
	addr := flag.String(
		"addr",
		"127.0.0.1:8081",
		"listen address (the daemon's engine url points here)",
	)
	model := flag.String(
		"model",
		"mock-8b-q4",
		"the model id this engine serves",
	)
	parallel := flag.Int("parallel", 2, "slots (concurrent sessions)")
	version := flag.String(
		"version",
		"0.9.1",
		"the /version self-report the daemon's advertisement carries (#83); "+
			"empty removes the route",
	)
	tokenDelay := flag.Duration(
		"token-delay",
		0,
		"per-token generation delay; a nonzero value paces the daemon's "+
			"self-benchmark",
	)
	usage.SetCommandLine("mock-engine [--flags]")
	flag.Parse()

	e, err := mockengine.New(mockengine.Config{
		Models:     []mockengine.Model{{ID: *model, Parallel: *parallel}},
		Version:    *version,
		TokenDelay: *tokenDelay,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "mockengine: %v\n", err)
		os.Exit(1)
	}
	fmt.Fprintf(
		os.Stderr,
		"mockengine serving http://%s (model %s, %d slots, token-delay %s)\n",
		*addr,
		*model,
		*parallel,
		tokenDelay.String(),
	)
	log.Fatal(http.ListenAndServe(*addr, e.Handler()))
}
