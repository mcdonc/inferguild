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

// allowEntry is one allowlist name. ship names the direction it
// guards: a driver library must never SHIP in the bundle (it would
// shadow the host's and break the driver seam), and must never
// resolve against the host unless it is on the list.
type allowEntry struct {
	pattern string
	ship    bool // the bundle may legitimately carry it
}

// The driver allowlist (issue #64): the library names a shipped
// ELF's DT_NEEDED may resolve against the HOST, because they are the
// userland half of the member machine's kernel driver. The installer
// never touches drivers (DESIGN: beadle distribution), so the bundle
// must not carry them either — a build that shipped one would shadow
// the host's and break the driver seam. Both directions are
// enforced: a DT_NEEDED outside the bundle must be on the list, and
// a listed name must not appear as a bundle member unless the entry
// says it may. Anything else that resolves outside the bundle fails
// the audit, and a failing audit fails the lane, so the invariant
// holds on every build.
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
var allowlist = map[Backend][]allowEntry{
	// The portable floor: everything resolves in-bundle, and no
	// driver name may ship.
	CPU: {},
	// The Vulkan loader may resolve against the host (the member
	// machine supplies the ICD); the bundle layout ships the loader
	// anyway, so this is the one entry whose name may appear as a
	// member.
	Vulkan: {{pattern: "libvulkan.so.1", ship: true}},
	// libggml-cuda links the driver API directly: DT_NEEDED
	// libcuda.so.1 is the one expected host edge — and libcuda
	// itself is exactly the file the bundle must never carry.
	CUDA12: {{pattern: "libcuda.so.1"}},
	// Deferred backend; the entry is here so a rocm build audits
	// against the seam DESIGN names before its first lane run.
	ROCm: {{pattern: "libhsa-*"}},
}

// allowedHost reports whether name may resolve against the host.
func allowedHost(b Backend, name string) bool {
	for _, e := range allowlist[b] {
		if matchEntry(e.pattern, name) {
			return true
		}
	}
	return false
}

// forbiddenMember reports whether name is a driver library that
// must never ship. The rule is global: the driver families any
// backend names as host-only (libcuda, libhsa-*) are shadow hazards
// in every bundle, not just their own — the cpu bundle carries the
// same rule as the cuda one. Shippable entries (the vulkan loader)
// are excluded.
func forbiddenMember(_ Backend, name string) bool {
	for _, entries := range allowlist {
		for _, e := range entries {
			if !e.ship && matchEntry(e.pattern, name) {
				return true
			}
		}
	}
	return false
}

// matchEntry: entries are exact names or trailing-* globs (libhsa-*).
func matchEntry(pattern, name string) bool {
	return pattern == name ||
		(strings.HasSuffix(pattern, "*") &&
			strings.HasPrefix(name, strings.TrimSuffix(pattern, "*")))
}

// allowPatterns returns the backend's allowlist patterns, for the
// command's report line.
func allowPatterns(b Backend) []string {
	pats := make([]string, len(allowlist[b]))
	for i, e := range allowlist[b] {
		pats[i] = e.pattern
	}
	return pats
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
	// member of lib/ or bin/ carries that name. ReadDir lists
	// symlinks too, and that is deliberate — the SONAME a binary
	// needs (libstdc++.so.6) is usually the symlink, not the real
	// file beside it. The anti-shadow rule below is the counterweight:
	// a member name the backend must never ship fails the audit
	// before resolution can bless it.
	resolves := map[string]bool{}
	members := map[string]bool{}
	for _, sub := range []string{"bin", "lib"} {
		names, err := entries(bundleDir, sub)
		if err != nil {
			bad = append(bad, fmt.Sprintf("%s: %v", sub, err))
			continue
		}
		for _, name := range names {
			resolves[name] = true
			members[sub+"/"+name] = true
		}
	}

	// The anti-shadow direction: a driver library on disk (any
	// member name a non-shippable allowlist entry matches) shadows
	// the host's and breaks the seam. Not triggerable by today's
	// closures, but the audit is the invariant's keeper, so it
	// fails the build rather than trusting the closure to stay
	// clean.
	for member := range members {
		name := member[strings.Index(member, "/")+1:]
		if forbiddenMember(b, name) {
			bad = append(bad, fmt.Sprintf(
				"%s: driver library %q must never ship in the bundle — it would shadow "+
					"the host's",
				member,
				name,
			))
		}
	}

	files, ferr := elfFiles(bundleDir)
	if ferr != nil {
		bad = append(bad, fmt.Sprintf("walk: %v", ferr))
	}
	for _, rel := range files {
		needed, err := readNeeded(filepath.Join(bundleDir, rel))
		if err != nil {
			bad = append(bad, fmt.Sprintf("%s: %v", rel, err))
			continue
		}
		for _, n := range needed {
			switch {
			case resolves[n]:
				// Resolves inside the bundle.
			case allowedHost(b, n):
				// The driver allowlist: the host's job.
			default:
				bad = append(bad, fmt.Sprintf(
					"%s: DT_NEEDED %q resolves neither in the bundle nor on the %s allowlist",
					rel,
					n,
					b,
				))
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
	if _, err := os.Stat(
		filepath.Join(bundleDir, "lib", "libc.so.6"),
	); err != nil {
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
		return "", fmt.Errorf(
			"the bundle does not carry a loader (lib/ld-linux-*.so.*)",
		)
	}
	return filepath.Base(matches[0]), nil
}

// entries lists a bundle directory's member names, sorted. An
// unreadable directory is an error, not an empty list: the audit
// refuses to bless what it cannot see.
func entries(bundleDir, sub string) ([]string, error) {
	list, err := os.ReadDir(filepath.Join(bundleDir, sub))
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range list {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	return names, nil
}

// elfFiles returns every regular ELF file under the bundle, as
// bundle-relative paths. Symlinks are skipped: their targets are
// walked as real files in their own right. A walk error surfaces as
// (nil, err) — the caller reports it rather than auditing a subtree
// it could not read.
func elfFiles(bundleDir string) ([]string, error) {
	var out []string
	err := filepath.WalkDir(
		bundleDir,
		func(path string, d fs.DirEntry, err error) error {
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
		},
	)
	if err != nil {
		return nil, err
	}
	sort.Strings(out)
	return out, nil
}

func isElfMagic(b []byte) bool {
	return b[0] == 0x7f && b[1] == 'E' && b[2] == 'L' && b[3] == 'F'
}
