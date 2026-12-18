// The engine bundle audit (issue #64): every DT_NEEDED of every
// shipped ELF must resolve inside the bundle or on the driver
// allowlist. The rule set lives here; the command in main.go and
// the tests share it.
package main

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Backend is one bundle identity of the pinned matrix.
type Backend string

const (
	CPU    Backend = "cpu"
	Vulkan Backend = "vulkan"
	CUDA12 Backend = "cuda12"
	ROCm   Backend = "rocm"
)

// The driver allowlist (issue #64): the library names a shipped
// ELF's DT_NEEDED may resolve against the HOST, because they are the
// userland half of the member machine's kernel driver. The installer
// never touches drivers (DESIGN: beadle distribution), so the bundle
// never carries them either — a build that shipped one would shadow
// the host's and break the driver seam. Anything else that resolves
// outside the bundle fails the audit, and a failing audit fails the
// lane, so the invariant holds on every build.
//
// The host surface BEYOND these names, the ICDs, is exercised only
// through runtime dlopen from the driver libraries themselves. A
// dlopen is not a DT_NEEDED, so no audit rule can name it; the seam
// is spelled out here per backend instead:
//
//	cuda12: the NVIDIA driver's ICD pulls the rest of the driver
//	        userland (libnvidia-*.so.* and friends).
//	vulkan: the loader in lib/ dlopens the host ICD. Mesa's ICD
//	        pulls host LLVM (libLLVM-*.so.*), libdrm_*.so.*,
//	        libz.so.1, and the X11/Wayland stacks it was built
//	        against. NVIDIA's ICD pulls libnvidia-*.so.*.
//	rocm:   the ROCm runtime loads libhsa-*.so.*, which pulls the
//	        host's roc* libraries.
var allowlist = map[Backend][]string{
	// The portable floor: everything resolves in-bundle.
	CPU: {},
	// The Vulkan loader may resolve against the host (the member
	// machine supplies the ICD); the bundle layout ships the
	// loader anyway, and in-bundle resolution wins.
	Vulkan: {"libvulkan.so.1"},
	// libggml-cuda links the driver API directly: DT_NEEDED
	// libcuda.so.1 is the one host edge the bundle must tolerate.
	CUDA12: {"libcuda.so.1"},
	// Deferred backend; the entry is here so a rocm build audits
	// against the seam DESIGN names before its first lane run.
	ROCm: {"libhsa-*"},
}

// allowed reports whether name is on the backend's driver allowlist.
// Entries are exact names or trailing-* globs (libhsa-*).
func allowed(b Backend, name string) bool {
	for _, pat := range allowlist[b] {
		if pat == name || (strings.HasSuffix(pat, "*") && strings.HasPrefix(name, strings.TrimSuffix(pat, "*"))) {
			return true
		}
	}
	return false
}

// check walks the bundle and returns its violations, sorted: every
// DT_NEEDED of every shipped ELF that resolves neither inside the
// bundle nor on the backend's allowlist, plus any missing piece of
// the hermetic-launch layout.
func check(bundleDir string, b Backend) []string {
	var bad []string
	if err := layoutPins(bundleDir); err != nil {
		bad = append(bad, err.Error())
	}

	// The in-bundle resolution set: a DT_NEEDED resolves when a
	// member of lib/ or bin/ carries that name (libggml-vulkan's
	// backend binaries sit next to the engine in bin/, so both
	// directories count).
	resolves := map[string]bool{}
	for _, sub := range []string{"bin", "lib"} {
		for _, name := range entries(bundleDir, sub) {
			resolves[name] = true
		}
	}

	for _, rel := range elfFiles(bundleDir) {
		needed, err := readNeeded(filepath.Join(bundleDir, rel))
		if err != nil {
			bad = append(bad, fmt.Sprintf("%s: %v", rel, err))
			continue
		}
		for _, n := range needed {
			switch {
			case resolves[n]:
				// Resolves inside the bundle.
			case allowed(b, n):
				// The driver allowlist: the host's job.
			default:
				bad = append(bad, fmt.Sprintf(
					"%s: DT_NEEDED %q resolves neither in the bundle nor on the %s allowlist",
					rel, n, b))
			}
		}
	}
	sort.Strings(bad)
	return bad
}

// layoutPins asserts the hermetic-launch shape: bin/llama-server
// (the real engine), bin/llama-server-run (the wrapper the beadle
// execs), and the bundled loader plus libc.so.6 in lib/. The audit
// is the launch story's structural half: with these present, the
// wrapper's exec through lib/ld-linux runs the engine on the
// bundle's own glibc, whatever the host's is.
func layoutPins(bundleDir string) error {
	for _, member := range []string{"bin/llama-server", "bin/llama-server-run"} {
		info, err := os.Stat(filepath.Join(bundleDir, member))
		if err != nil {
			return fmt.Errorf("missing %s: %w", member, err)
		}
		if info.Mode()&0o111 == 0 {
			return fmt.Errorf("%s is not executable", member)
		}
	}
	if _, err := findLoader(filepath.Join(bundleDir, "lib")); err != nil {
		return err
	}
	if _, err := os.Stat(filepath.Join(bundleDir, "lib", "libc.so.6")); err != nil {
		return fmt.Errorf("the bundle does not carry libc.so.6: %w", err)
	}
	return nil
}

// findLoader returns the bundled loader's name (lib/ld-linux-*.so.*).
func findLoader(lib string) (string, error) {
	matches, err := filepath.Glob(filepath.Join(lib, "ld-linux-*.so.*"))
	if err != nil {
		return "", err
	}
	if len(matches) == 0 {
		return "", fmt.Errorf("the bundle does not carry a loader (lib/ld-linux-*.so.*)")
	}
	return filepath.Base(matches[0]), nil
}

// entries lists a bundle directory's member names, sorted.
func entries(bundleDir, sub string) []string {
	list, err := os.ReadDir(filepath.Join(bundleDir, sub))
	if err != nil {
		return nil
	}
	var names []string
	for _, e := range list {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	return names
}

// elfFiles returns every regular ELF file under the bundle, as
// bundle-relative paths. Symlinks are skipped: their targets are
// walked as real files in their own right.
func elfFiles(bundleDir string) []string {
	var out []string
	err := filepath.WalkDir(bundleDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !d.Type().IsRegular() {
			return nil
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		magic := make([]byte, 4)
		_, rerr := io.ReadFull(f, magic)
		f.Close()
		if rerr != nil && rerr != io.ErrUnexpectedEOF {
			return rerr
		}
		if rerr == nil && isElfMagic(magic) {
			rel, rerr := filepath.Rel(bundleDir, path)
			if rerr != nil {
				return rerr
			}
			out = append(out, rel)
		}
		return nil
	})
	if err != nil {
		return nil
	}
	sort.Strings(out)
	return out
}

func isElfMagic(b []byte) bool {
	return b[0] == 0x7f && b[1] == 'E' && b[2] == 'L' && b[3] == 'F'
}
