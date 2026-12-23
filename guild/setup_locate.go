package main

// The intake verbs that look at the disk: locate (where do the
// weights live?) and check (what exactly is in that directory?)
// (#148). Both run the proposal lane's own set detection —
// propose.ContainerFiles — so what intake prints is what the lane
// will later hash; a candidate that checks clean here cannot
// refuse at serve time for its layout.
//
// locate scans the usual roots and matches a served id against
// directory paths and file names; it prints candidates, never a
// verdict. check runs the detection for one declared container and
// prints the file names and their byte total — "index + 2 shards,
// 13.4 GiB" in machine form. A wrong path fails here, at intake,
// not silently days later at the daemon's boot.

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/mcdonc/inferguild/guild/internal/propose"
	"github.com/mcdonc/inferguild/protocol"
)

// setupContainers is the detection order, most specific first: the
// single-file formats are unambiguous, the marker formats carry
// their quant config, and the index formats come last — an exl2
// set is safetensors-shaped, so both detect and the member's word
// picks between them.
var setupContainers = []string{
	protocol.ContainerGGUF,
	protocol.ContainerRad,
	protocol.ContainerNVFP4,
	protocol.ContainerEXL3,
	protocol.ContainerSafetensors,
	protocol.ContainerEXL2,
}

// maxScanDirs bounds locate's walk. A root deeper than the bound
// is reported truncated, not silently dropped: a candidate past
// the bound is a candidate the member can name with --path on
// check, which needs no walk at all.
const maxScanDirs = 2000

// maxScanDepth bounds how far below each root locate descends. An
// HF snapshot sits three levels under the hub root
// (models--org--name/snapshots/<rev>); six covers every layout the
// scan knows without reading whole trees.
const maxScanDepth = 6

// fileFact is one file of a detected set: name and size. The
// proposal carries sha256 too, but hashing is the lane's job —
// intake measures layout, not bytes.
type fileFact struct {
	Name  string `json:"name"`
	Bytes int64  `json:"bytes"`
}

// detectedSet is one container's set as detected in a directory.
type detectedSet struct {
	Container string     `json:"container"`
	Files     []fileFact `json:"files"`
	Total     int64      `json:"total_bytes"`
}

// setupLocateCandidate is one locate hit.
type setupLocateCandidate struct {
	Path       string   `json:"path"`
	Containers []string `json:"containers"`
	Bytes      int64    `json:"bytes"`
}

// setupLocateResult is locate's JSON answer. Dirs carries the
// directories the walk considered — an agent can name any of them
// to check with --path. TranslatedFrom names the engine-side path
// when the candidates were found under a host path that a running
// container's volume mounts translated (#246).
type setupLocateResult struct {
	ID             string                 `json:"id"`
	Roots          int                    `json:"roots_scanned"`
	Dirs           []string               `json:"dirs_scanned"`
	Truncated      bool                   `json:"truncated"`
	Candidates     []setupLocateCandidate `json:"candidates"`
	TranslatedFrom string                 `json:"translated_from,omitempty"`
}

// runSetupLocate answers `setup locate --id ID [--path DIR]`: the
// usual roots scanned for directories whose names or files match
// the id, each with the containers its contents detect as. With
// --path, no walk runs — the named directory is the only candidate
// (the escape hatch for weights outside the usual roots, and the
// agent recipe's fallback when the launcher says where the engine
// loaded from).
func runSetupLocate(args []string) int {
	fs := setupFlagSet("locate")
	id := fs.String("id", "", "the model id probe served")
	path := fs.String("path", "", "check only this directory")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *id == "" && *path == "" {
		setupNote("locate needs --id (scan the usual roots) or " +
			"--path (check one directory)")
		return 2
	}
	res := setupLocateResult{ID: *id}
	if *path != "" {
		res.Candidates = locateOne(*path)
		// The path the engine serves may be the engine's own view —
		// a container's /models, say — and this machine does not
		// hold it. A running container's volume mounts translate
		// the view into the host's (#246).
		_, statErr := os.Stat(*path)
		if len(res.Candidates) == 0 && statErr != nil {
			if host, name, ok := translateEnginePath(*path); ok {
				setupNote("%s is the engine's own path — container %s "+
					"mounts it here as %s", *path, name, host)
				res.TranslatedFrom = *path
				res.Candidates = locateOne(host)
			}
		}
		setupPrint(res)
		if len(res.Candidates) == 0 {
			return 1
		}
		return 0
	}
	dirs, roots, truncated := scanRoots()
	res.Roots = roots
	res.Dirs = dirs
	res.Truncated = truncated
	for _, dir := range dirs {
		if !idMatches(dir, *id) {
			continue
		}
		c := locateOne(dir)
		res.Candidates = append(res.Candidates, c...)
	}
	setupPrint(res)
	if len(res.Candidates) == 0 {
		setupNote(
			"no candidate for %q in the usual roots — find the weights "+
				"another way (the engine's launcher says where it loaded "+
				"from) and pass --path; a path this machine does not hold "+
				"translates through a running container's volume mounts",
			*id,
		)
		return 1
	}
	return 0
}

// locateOne detects one directory and returns its candidate shape
// (empty when nothing detects — a directory with no recognizable
// set is a fact, not an error).
func locateOne(dir string) []setupLocateCandidate {
	sets := detectAll(dir)
	if len(sets) == 0 {
		return nil
	}
	containers := make([]string, 0, len(sets))
	for _, s := range sets {
		containers = append(containers, s.Container)
	}
	return []setupLocateCandidate{{
		Path:       dir,
		Containers: containers,
		Bytes:      sets[0].Total,
	}}
}

// detectAll runs every container's detection against dir and
// returns the sets that detect, in setupContainers' order (the
// first entry is the best guess).
func detectAll(dir string) []detectedSet {
	var sets []detectedSet
	for _, c := range setupContainers {
		names, err := propose.ContainerFiles(c, dir)
		if err != nil || len(names) == 0 {
			continue
		}
		set := detectedSet{Container: c}
		for _, n := range names {
			st, err := os.Stat(filepath.Join(dir, n))
			if err != nil {
				// The detection named a file the directory does
				// not hold (an index naming a missing shard) —
				// the set does not measure whole, so it does not
				// detect.
				set = detectedSet{}
				break
			}
			set.Files = append(set.Files,
				fileFact{Name: n, Bytes: st.Size()})
			set.Total += st.Size()
		}
		if len(set.Files) > 0 {
			sets = append(sets, set)
		}
	}
	return sets
}

// idMatches reports whether the id's normalized form appears in the
// directory's path or in any file name it holds — "qwen4-35b"
// against models--Qwen--Qwen4-35B or
// Qwen4-35B-Q4_K_M.gguf. Punctuation-insensitive on both sides:
// engines, quant suffixes, and org prefixes spell freely.
func idMatches(dir, id string) bool {
	normID := normToken(id)
	if normID == "" {
		return false
	}
	if strings.Contains(normToken(dir), normID) {
		return true
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if strings.Contains(normToken(e.Name()), normID) {
			return true
		}
	}
	return false
}

// normToken lowercases and keeps only letters and digits — the one
// normalization every naming scheme in the wild survives.
func normToken(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// scanRoots walks the usual roots and returns the directories to
// consider, the count of roots that existed, and whether the scan
// hit the directory bound.
func scanRoots() (dirs []string, roots int, truncated bool) {
	seenRoots := map[string]bool{}
	for _, r := range locateRoots() {
		if seenRoots[r] {
			continue
		}
		seenRoots[r] = true
		st, err := os.Stat(r)
		if err != nil || !st.IsDir() {
			continue
		}
		roots++
		found, trunc := walkDirs(r, maxScanDepth, maxScanDirs)
		dirs = append(dirs, found...)
		if trunc {
			truncated = true
		}
		if truncated {
			break
		}
	}
	return dirs, roots, truncated
}

// locateRoots names the places weights live on a member's machine:
// the HF hub cache, LM Studio's two homes, the plain directories
// the guild's own docs name, and the per-service model directories
// under /var/lib — an engine's own state dir often holds the
// weights it serves (/var/lib/radiance/models among them, #246).
// Missing roots are skipped by scanRoots; the list is deduplicated
// there too (HF_HOME can point at the default).
func locateRoots() []string {
	home, err := os.UserHomeDir()
	if err != nil {
		home = ""
	}
	hub := os.Getenv("HF_HOME")
	if hub == "" && home != "" {
		hub = filepath.Join(home, ".cache", "huggingface")
	}
	var roots []string
	if hub != "" {
		roots = append(roots, filepath.Join(hub, "hub"))
	}
	if home != "" {
		roots = append(roots,
			filepath.Join(home, ".lmstudio", "models"),
			filepath.Join(home, ".cache", "lm-studio", "models"),
			filepath.Join(home, "models"),
		)
	}
	roots = append(roots, "/opt/models", "/var/lib/models")
	if globbed, gerr := filepath.Glob(libModelsGlob); gerr == nil {
		roots = append(roots, globbed...)
	}
	return roots
}

// libModelsGlob names the per-service model directories: an
// engine's state dir holds the weights it serves, one directory
// per service (/var/lib/radiance/models among them, #246). The
// glob is a variable so a test can point it at a sandbox.
var libModelsGlob = "/var/lib/*/models"

// walkDirs collects subdirectories of root, bounded by limit
// directories total and by depth: a directory six separators below
// the root (seven levels) is the deepest candidate, which covers
// every layout the scan knows. The root itself is a candidate (a
// member may point a model dir straight at a root). Symlinked
// directories are not followed — the HF cache's snapshots are real
// directories, and a symlink tree is an engine's business.
func walkDirs(
	root string,
	depth, limit int,
) (dirs []string, truncated bool) {
	count := 0
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil // unreadable: skip, keep walking
		}
		if count >= limit {
			truncated = true
			return filepath.SkipAll
		}
		if d.IsDir() {
			rel, rerr := filepath.Rel(root, p)
			if rerr == nil && strings.Count(rel, string(filepath.Separator)) > depth {
				return filepath.SkipDir
			}
			count++
			dirs = append(dirs, p)
		}
		return nil
	})
	if err != nil {
		return dirs, truncated
	}
	sort.Strings(dirs)
	return dirs, truncated
}

// ---------------------------------------------------------------- check

// setupCheckResult is check's JSON answer.
type setupCheckResult struct {
	Path      string     `json:"path"`
	Container string     `json:"container"`
	Files     []fileFact `json:"files"`
	Total     int64      `json:"total_bytes"`
	// ResolvedFrom names the directory the answer actually came
	// from when the HF layout stood between: a path naming the
	// models--org--model top directory carries no set files (they
	// live under snapshots/<rev>/), so check verifies the snapshot
	// and reports that one.
	ResolvedFrom string `json:"resolved_from,omitempty"`
}

// runSetupCheck answers `setup check --container C --path DIR`:
// the set's file names and byte total, or a structured refusal.
// A path naming an HF model's top directory resolves to the one
// snapshot that holds a set; zero or several refuse — the member's
// engine loads exactly one, and which one is not guessable.
func runSetupCheck(args []string) int {
	fs := setupFlagSet("check")
	container := fs.String("container", "",
		"the container format: gguf, rad, safetensors, exl2, exl3, nvfp4")
	path := fs.String("path", "", "the directory the container lies in")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	switch {
	case *path == "":
		setupNote("check needs --path")
		return 2
	case *container == "":
		setupNote("check needs --container " +
			"(gguf, rad, safetensors, exl2, exl3, nvfp4)")
		return 2
	}
	res, err := checkSet(*container, *path)
	if err != nil {
		setupPrint(struct {
			Error string `json:"error"`
		}{Error: err.Error()})
		return 1
	}
	setupPrint(res)
	return 0
}

// checkSet runs one container's detection against path, resolving
// the HF layout when the direct detection finds no set. The error
// strings are the agent's diagnosis: they name what was missing and
// where, so a wrong path fails at intake with a reason.
func checkSet(container, path string) (*setupCheckResult, error) {
	names, err := propose.ContainerFiles(container, path)
	if err == nil && len(names) > 0 {
		return factResult(path, container, names)
	}
	snap, ok, serr := resolveHFSnapshot(container, path)
	if serr != nil {
		return nil, serr
	}
	if ok {
		names, derr := propose.ContainerFiles(container, snap)
		if derr != nil || len(names) == 0 {
			return nil, fmt.Errorf(
				"%s in %s: %v", container, snap, derr)
		}
		res, ferr := factResult(snap, container, names)
		if res != nil {
			res.ResolvedFrom = path
		}
		return res, ferr
	}
	if err != nil {
		return nil, fmt.Errorf("%s in %s: %v", container, path, err)
	}
	return nil, fmt.Errorf(
		"%s in %s: the directory holds no set for that container",
		container, path,
	)
}

// factResult stats the named files and builds check's answer. A
// file the detection named but the directory does not hold is a
// refusal — the set must measure whole (the lane's own rule).
func factResult(
	dir, container string,
	names []string,
) (*setupCheckResult, error) {
	res := &setupCheckResult{Path: dir, Container: container}
	for _, n := range names {
		st, err := os.Stat(filepath.Join(dir, n))
		if err != nil {
			return nil, fmt.Errorf(
				"%s in %s: %w — the set must measure whole",
				n, dir, err,
			)
		}
		res.Files = append(res.Files, fileFact{Name: n, Bytes: st.Size()})
		res.Total += st.Size()
	}
	return res, nil
}

// resolveHFSnapshot resolves an HF hub layout: when path is a
// models--org--model top directory (or names a snapshots dir), the
// set files live under snapshots/<rev>/. Exactly one snapshot
// holding a set resolves; zero or several refuse — ambiguity is a
// refusal, not a guess. ok is false when the path is not an HF
// layout at all (plain directories skip this entirely).
func resolveHFSnapshot(
	container, path string,
) (string, bool, error) {
	snapRoot := filepath.Join(path, "snapshots")
	fi, err := os.Stat(snapRoot)
	if err != nil || !fi.IsDir() {
		return "", false, nil
	}
	revs, err := os.ReadDir(snapRoot)
	if err != nil {
		return "", false, fmt.Errorf("read %s: %w", snapRoot, err)
	}
	var hits []string
	for _, rev := range revs {
		if !rev.IsDir() {
			continue
		}
		dir := filepath.Join(snapRoot, rev.Name())
		if names, derr := propose.ContainerFiles(container, dir); derr == nil &&
			len(names) > 0 {
			hits = append(hits, dir)
		}
	}
	switch len(hits) {
	case 1:
		return hits[0], true, nil
	case 0:
		return "", false, fmt.Errorf(
			"%s is an HF layout (snapshots/ exists) but no snapshot "+
				"holds a %s set", path, container,
		)
	default:
		return "", false, fmt.Errorf(
			"%s holds %d snapshots with a %s set — which one the "+
				"engine loads is not guessable; pass --path naming "+
				"the snapshot directory",
			path, len(hits), container,
		)
	}
}
