// Package release is the guildhall's release channel (issue #54):
// it serves the artifact set CI produced — the guild binaries per
// GOOS/GOARCH, their checksums, and the guild.sh installer — at
// stable URLs. Attach-only (#110): the set is serving binaries; no
// engine bundles exist.
//
// The integrity rule is boot-time and total: Open verifies the whole
// directory before the guildhall serves a byte of it. Every listed
// artifact must hash exactly against the staged SHA256SUMS, the
// directory must hold nothing unlisted, and the set must carry a
// guild version stamp. A guildhall that cannot prove its release set
// coherent does not boot the channel. There is no signature: the set
// comes from a trust root bigger than this channel — a Nix closure
// pinned by narHash (issue #168), or the operator's own staging —
// and the checksums keep honest what that root already vouches for.
// (Members verify their downloads against the same sums on their
// side; the guildhall's boot check is coherence, not a trust
// anchor.)
//
// The set itself is CI's product (the release workflow builds it) or
// a Nix release-set build. This package never signs, never writes:
// it reads a directory and serves it.
package release

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/mcdonc/inferguild/internal/catalog"
)

// installerSrc is the guild.sh installer, served at /guild.sh. It
// lives with this package so the served script and the server are
// one artifact: the guildhall always offers the installer that
// speaks its own URL layout and manifest. /guild.sh still serves —
// as a redirect — so an old invite mail's link keeps working; the
// rename itself is #157's.
//
//go:embed guild.sh
var installerSrc []byte

// OriginPlaceholder inside guild.sh is replaced with the
// guildhall's own public base URL before serving, so
// `curl -fsSL https://<guildhall>/guild.sh | sh` needs no argument:
// the script defaults to the hall it was fetched from. A script run
// from a checkout (placeholder unreplaced) demands the URL as an
// argument instead of guessing. An unsafe base (SafeOrigin false)
// is never stamped: the placeholder stays, and the script demands
// an explicit URL instead of shipping shell code into a root shell.
const OriginPlaceholder = "__GUILDHALL_URL__"

// safeOriginPattern is what may be stamped into the installer: a
// URL-shaped string with no shell metacharacters. The stamped copy
// becomes root-executing sh on member machines.
var safeOriginPattern = regexp.MustCompile(`^[A-Za-z0-9.:/_+-]+$`)

// SafeOrigin says whether a base URL may be stamped into guild.sh.
// The guildhall warns (and serves the unstamped script) when its
// configured base fails this; InstallerHandler enforces it too, so
// the stamp site is safe for every caller.
func SafeOrigin(base string) bool {
	return safeOriginPattern.MatchString(base)
}

// The metadata files a release dir may hold beside the archives.
// SHA256SUMS is the checksum index the installer re-verifies
// against; guild.version is the stamped guild build this set
// carries; guild-engine-signing.pub the public half members pin as
// their catalog trust root (the installer downloads it).
var metadataFiles = map[string]bool{
	"SHA256SUMS":               true,
	"guild.version":            true,
	"guild-engine-signing.pub": true,
}

// Config opens a release channel over one staged directory. There
// is no key: the set's trust lives in wherever it came from — the
// closure, or the operator's staging — and this package's job is
// coherence, not provenance.
type Config struct {
	Dir string
}

// Channel is an opened, fully verified release set ready to serve.
type Channel struct {
	artifacts map[string]artifact // the served whitelist
	manifest  []byte
	version   string // the served guild's stamped version
}

// artifact is one servable file: a whitelist entry pinned by
// SHA256SUMS at Open time, or one of the metadata files.
type artifact struct {
	path    string
	modtime time.Time
}

// Open reads, verifies, and indexes the release dir. Every failure
// is a boot refusal for the caller: a release set that cannot prove
// itself is never half-served.
func Open(cfg Config) (*Channel, error) {
	names, err := dirFileNames(cfg.Dir)
	if err != nil {
		return nil, err
	}
	sums, err := readSums(cfg.Dir)
	if err != nil {
		return nil, err
	}
	if err := checkCoverage(cfg.Dir, names, sums); err != nil {
		return nil, err
	}
	if err := hashAll(cfg.Dir, sums); err != nil {
		return nil, err
	}
	arts, err := indexArtifacts(cfg.Dir, sums)
	if err != nil {
		return nil, err
	}
	man, err := buildManifest(cfg.Dir, sums)
	if err != nil {
		return nil, err
	}
	ver, err := readGuildVersion(cfg.Dir)
	if err != nil {
		return nil, err
	}
	return &Channel{artifacts: arts, manifest: man, version: ver}, nil
}

// indexArtifacts builds the served whitelist: the sums, the pinned
// public half, every sums-covered archive, and the staged metadata
// (the guild version stamp). checkCoverage has already ruled out
// anything else in the dir, so a metadata name that is absent is
// simply not staged, and anything else is an error.
func indexArtifacts(
	dir string,
	sums map[string]string,
) (map[string]artifact, error) {
	arts := make(map[string]artifact, len(sums)+len(metadataFiles))
	for _, name := range sumsNames() {
		a, err := statArtifact(dir, name)
		if err != nil {
			return nil, err
		}
		arts[name] = a
	}
	for _, name := range mapKeys(sums) {
		a, err := statArtifact(dir, name)
		if err != nil {
			return nil, err
		}
		arts[name] = a
	}
	for name := range metadataFiles {
		if _, done := arts[name]; done {
			continue
		}
		a, err := statArtifact(dir, name)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, err
		}
		arts[name] = a
	}
	return arts, nil
}

// Handler serves GET /release/<file> for the verified set plus the
// derived manifest at /release/manifest.json. Anything else is 404:
// the whitelist is the whole surface, so an unlisted file (a
// half-staged dir, an editor's leftover) is simply not servable —
// and the guildhall would have refused to boot the channel over it
// anyway. Paths cannot traverse: only exact whitelist names resolve.
func (c *Channel) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !getOrHead(r) {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "release: GET only", http.StatusMethodNotAllowed)
			return
		}
		file := r.PathValue("file")
		if file == "manifest.json" {
			serveBytes(w, r, c.manifest, "application/json")
			return
		}
		a, ok := c.artifacts[file]
		if !ok {
			http.NotFound(w, r)
			return
		}
		f, err := os.Open(
			a.path,
		) //nolint:gosec // path is built from the verified whitelist
		if err != nil {
			http.Error(
				w,
				"release: artifact unread",
				http.StatusServiceUnavailable,
			)
			return
		}
		defer f.Close()
		w.Header().Set("X-Content-Type-Options", "nosniff")
		http.ServeContent(w, r, file, a.modtime, f)
	})
}

// InstallerHandler serves GET /guild.sh with the guildhall's own
// public base URL stamped in as the default, so the piped install
// needs no argument. base is the operator-facing origin the hall
// advertises (the same base link approvals use). An empty or unsafe
// base is never stamped: the served script keeps its placeholder and
// demands an explicit URL argument — operator-typed shell code does
// not ship to member machines.
func (c *Channel) InstallerHandler(base string) http.Handler {
	script := string(installerSrc)
	if base != "" && SafeOrigin(base) {
		script = strings.ReplaceAll(script, OriginPlaceholder, base)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !getOrHead(r) {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "release: GET only", http.StatusMethodNotAllowed)
			return
		}
		serveBytes(w, r, []byte(script), "application/x-sh")
	})
}

// OldRouteHandler serves one renamed release URL (/guild.sh,
// /guild-recipe) as a permanent redirect to its new name (#157):
// an old invite mail's pointer keeps working, and nothing serves
// the old artifact under the old name twice.
func OldRouteHandler(from, to string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !getOrHead(r) {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "release: GET only", http.StatusMethodNotAllowed)
			return
		}
		target := to
		if q := r.URL.RawQuery; q != "" {
			target += "?" + q
		}
		http.Redirect(w, r, target, http.StatusMovedPermanently)
	})
}

// getOrHead is the method gate both handlers share.
func getOrHead(r *http.Request) bool {
	return r.Method == http.MethodGet || r.Method == http.MethodHead
}

// serveBytes writes an in-memory artifact with a hard nosniff (a
// served script must never be sniffed into something executable
// another way).
func serveBytes(
	w http.ResponseWriter,
	r *http.Request,
	b []byte,
	ctype string,
) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Type", ctype+"; charset=utf-8")
	http.ServeContent(w, r, "", time.Time{}, strings.NewReader(string(b)))
}

// dirFileNames lists the directory's plain files (one level, no
// subdirectories — a release dir is flat by construction).
func dirFileNames(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("release: open dir: %w", err)
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() {
			return nil, fmt.Errorf(
				"release: %s: subdirectories do not belong in a release dir",
				e.Name(),
			)
		}
		names = append(names, e.Name())
	}
	sort.Strings(names)
	return names, nil
}

// readSums parses SHA256SUMS strictly: sha256sum's text format, one
// "hex  name" line per artifact, flat unique names. Strictness is
// the point: a malformed line is a hand-made set, and a hand-made
// set is exactly what this channel exists to refuse.
func readSums(dir string) (map[string]string, error) {
	raw, err := os.ReadFile(filepath.Join(dir, "SHA256SUMS"))
	if err != nil {
		return nil, fmt.Errorf(
			"release: no SHA256SUMS in the release dir (the staging "+
				"step writes it): %w",
			err,
		)
	}
	sums := map[string]string{}
	for i, line := range strings.Split(
		strings.TrimRight(string(raw), "\n"), "\n",
	) {
		if line == "" {
			return nil, fmt.Errorf(
				"release: SHA256SUMS line %d: empty line",
				i+1,
			)
		}
		hash, name, ok := strings.Cut(line, "  ")
		if !ok || !catalog.IsSha256Hex(hash) || name == "" ||
			strings.Contains(name, "/") || name != filepath.Base(name) ||
			name == "." || name == ".." || sums[name] != "" {
			return nil, fmt.Errorf(
				"release: SHA256SUMS line %d: not sha256sum text format for a unique "+
					"flat name: %q",
				i+1,
				line,
			)
		}
		sums[name] = hash
	}
	if len(sums) == 0 {
		return nil, fmt.Errorf("release: SHA256SUMS lists nothing")
	}
	return sums, nil
}

// checkCoverage enforces the two half-rules of a release dir: every
// archive present must be pinned by SHA256SUMS, and every pinned
// name must be present. Unlisted non-archive files are refused too,
// unless they are known metadata — the dir is exactly CI's staged
// set or it is nothing.
func checkCoverage(dir string, names []string, sums map[string]string) error {
	for _, n := range names {
		if n == "SHA256SUMS" {
			continue
		}
		if strings.HasSuffix(n, ".tar.gz") && sums[n] == "" {
			return fmt.Errorf(
				"release: %s is not in SHA256SUMS — the dir was staged or edited "+
					"outside the staging script",
				n,
			)
		}
		if !strings.HasSuffix(n, ".tar.gz") && sums[n] == "" &&
			!metadataFiles[n] {
			return fmt.Errorf(
				"release: %s is neither pinned nor known metadata — refuse the dir",
				n,
			)
		}
	}
	for name := range sums {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			return fmt.Errorf(
				"release: SHA256SUMS lists %s but it is not staged",
				name,
			)
		}
	}
	return nil
}

// hashAll hashes every listed artifact and refuses the first
// mismatch: what the sums pin is byte-for-byte what this dir holds,
// or the channel does not open.
func hashAll(dir string, sums map[string]string) error {
	for name, want := range sums {
		sum, err := fileSha256(filepath.Join(dir, name))
		if err != nil {
			// Unstaged-but-listed is refused earlier, by checkCoverage's
			// own stat; anything unreadable here is a read error.
			return fmt.Errorf("release: %s: %w", name, err)
		}
		if sum != want {
			return fmt.Errorf(
				"release: %s: sha256 mismatch (sums %s, found %s) — refuse the artifact",
				name,
				want,
				sum,
			)
		}
	}
	return nil
}

// Manifest is the advertised bundle set: the current guild version
// with every platform bundle's stable URL, hash, and size. An update
// check compares what a guild runs against this frame — the
// manifest is how a member learns there is a newer one to re-run
// the installer for. Attach-only (#110): the set is guild bundles;
// no engine bundles exist to advertise.
type Manifest struct {
	Schema int        `json:"schema"`
	Guild  guildEntry `json:"guild"`
	Sums   sumsRef    `json:"sums"`
}

type guildEntry struct {
	Version   string      `json:"version"`
	Platforms []bundleRef `json:"platforms"`
}

type bundleRef struct {
	OS     string `json:"os,omitempty"`
	Arch   string `json:"arch,omitempty"`
	File   string `json:"file"`
	Sha256 string `json:"sha256"`
	Bytes  int64  `json:"bytes"`
}

type sumsRef struct {
	File string `json:"file"`
	Key  string `json:"key"`
}

// buildManifest derives the advertisement from the verified set:
// names are parsed back into bundle identities, hashes come straight
// from the sums (already re-verified against the bytes), and the
// version fact comes from the staged file.
func buildManifest(dir string, sums map[string]string) ([]byte, error) {
	platforms := parseGuildNames(sums)
	if len(platforms) == 0 {
		return nil, fmt.Errorf(
			"release: no guild-*.tar.gz staged — the set is guild bundles (#110)",
		)
	}
	guildVer, err := readGuildVersion(dir)
	if err != nil {
		return nil, err
	}
	man := Manifest{
		Schema: 1,
		Guild:  guildEntry{Version: guildVer, Platforms: platforms},
		Sums: sumsRef{
			File: "SHA256SUMS",
			Key:  "guild-engine-signing.pub",
		},
	}
	sortRefs(man.Guild.Platforms)
	b, err := json.MarshalIndent(man, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("release: manifest: %w", err)
	}
	return append(b, '\n'), nil
}

// readGuildVersion reads the one-line stamped version of the set's
// guild binaries (what an update check compares).
func readGuildVersion(dir string) (string, error) {
	raw, err := os.ReadFile(filepath.Join(dir, "guild.version"))
	if err != nil {
		return "", fmt.Errorf(
			"release: guild archives staged but no guild.version (CI stamps it): %w",
			err,
		)
	}
	v := strings.TrimSpace(string(raw))
	if v == "" || len(v) > 100 || strings.ContainsAny(v, " \n\r\t") {
		return "", fmt.Errorf(
			"release: guild.version is not one short version line: %q",
			v,
		)
	}
	return v, nil
}

// parseGuildNames extracts bundle refs from the guild tarballs:
// guild-<goos>-<goarch>.tar.gz, the stable URL for each platform.
func parseGuildNames(sums map[string]string) []bundleRef {
	var refs []bundleRef
	for name := range sums {
		rest, ok := strings.CutSuffix(name, ".tar.gz")
		if !ok || !strings.HasPrefix(rest, "guild-") {
			continue
		}
		osName, arch, ok := strings.Cut(
			strings.TrimPrefix(rest, "guild-"),
			"-",
		)
		if !ok || osName == "" || arch == "" || strings.Contains(arch, "-") {
			continue
		}
		refs = append(
			refs,
			bundleRef{OS: osName, Arch: arch, File: name, Sha256: sums[name]},
		)
	}
	return refs
}

// sortRefs orders bundle refs by file name — the manifest is
// byte-stable for a given set, so update checks diff frames rather
// than reorderings.
func sortRefs(refs []bundleRef) {
	sort.Slice(refs, func(i, j int) bool { return refs[i].File < refs[j].File })
}

// statArtifact records one servable file's path and modtime for
// ServeContent (the size comes from the reader).
func statArtifact(dir, name string) (artifact, error) {
	st, err := os.Stat(filepath.Join(dir, name))
	if err != nil {
		return artifact{}, fmt.Errorf("release: %s: %w", name, err)
	}
	return artifact{path: filepath.Join(dir, name), modtime: st.ModTime()}, nil
}

// sumsNames is the index every channel serves beside the artifacts:
// the sums and the pinned public half.
func sumsNames() []string {
	return []string{"SHA256SUMS", "guild-engine-signing.pub"}
}

// mapKeys is sums' name list (sorted by the caller's map iteration
// happens inside statArtifact's error text only — order is
// irrelevant to the whitelist).
func mapKeys(sums map[string]string) []string {
	names := make([]string, 0, len(sums))
	for name := range sums {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// fileSha256 hashes one file (sha256sum text-compatible hex).
func fileSha256(path string) (string, error) {
	f, err := os.Open(
		path,
	) //nolint:gosec // path is built from the verified whitelist
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// fileExists is readGuildVersion's staging-debris check.
func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
