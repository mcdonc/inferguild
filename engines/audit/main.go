// Command engine-audit is the engines lane's structural gate for the
// hermetic bundles (issue #64): every DT_NEEDED of every shipped
// binary and library must resolve inside the bundle or appear on the
// driver allowlist. A violation fails the audit, and the lane runs
// the audit on every extracted archive, so the invariant holds on
// every build.
//
// The audit also pins the launch shape the bundled loader needs:
// bin/llama-server (the engine), bin/llama-server-run (the wrapper
// the daemon execs), and the bundle's own loader and libc in lib/.
// The host's glibc is irrelevant to a bundle that passes: the
// wrapper launches through lib/ld-linux, and the only loads the
// process resolves outside the bundle are the driver libraries the
// allowlist names.
//
// Usage:
//
//	engine-audit --bundle <dir> --backend <cpu|vulkan|cuda12|rocm>
//	engine-audit --selftest
//
// The selftest plants a deliberately broken bundle (an ELF whose
// dependencies resolve nowhere) and asserts the audit fails it, then
// a repaired one and asserts it passes — the proof that the audit
// detects what it exists to detect.
package main

import (
	"flag"

	"fmt"
	"github.com/mcdonc/inferguild/internal/usage"
	"log/slog"
	"os"
	"path/filepath"
)

func main() {
	os.Exit(run())
}

func run() int {
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	bundle := flag.String("bundle", "", "extracted bundle directory to audit")
	backend := flag.String(
		"backend",
		"",
		"bundle backend: cpu, vulkan, cuda12, rocm",
	)
	selftest := flag.Bool(
		"selftest",
		false,
		"run the audit against deliberately broken fixtures",
	)
	usage.SetCommandLine("engine-audit [--bundle DIR --backend NAME | --selftest]")
	flag.Parse()

	if *selftest {
		if err := selfTest(); err != nil {
			log.Error("engine-audit: the selftest failed", "err", err)
			return 1
		}
		fmt.Println(
			"engine-audit: selftest passed — a broken bundle fails, a repaired one " +
				"passes",
		)
		return 0
	}

	if *bundle == "" || *backend == "" {
		flag.Usage()
		return 2
	}
	b := Backend(*backend)
	if _, ok := allowlist[b]; !ok {
		log.Error(
			"engine-audit: unknown backend",
			"backend",
			*backend,
			"want",
			"cpu, vulkan, cuda12, rocm",
		)
		return 2
	}

	violations := check(*bundle, b)
	loader := loaderName(*bundle)
	fmt.Printf("engine-audit: %s bundle %s\n", b, *bundle)
	if loader != "" {
		fmt.Printf("engine-audit: bundled loader %s\n", loader)
	}
	elves, elfErr := elfFiles(*bundle)
	count := len(elves)
	if elfErr != nil {
		count = 0
	}
	fmt.Printf(
		"engine-audit: %d ELF members audited, allowlist %v\n",
		count,
		allowPatterns(b),
	)
	if len(violations) > 0 {
		for _, v := range violations {
			fmt.Printf("engine-audit: VIOLATION: %s\n", v)
		}
		fmt.Printf("engine-audit: FAIL: %d violation(s)\n", len(violations))
		return 1
	}
	fmt.Println(
		"engine-audit: PASS — every DT_NEEDED resolves in-bundle or on the " +
			"driver allowlist",
	)
	return 0
}

func loaderName(bundle string) string {
	name, err := findLoader(filepath.Join(bundle, "lib"))
	if err != nil {
		return ""
	}
	return name
}
