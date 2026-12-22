// Package propose is the daemon's half of the catalog intake
// (PROTOCOL.md §11, issue #119): a model the member's engine serves
// but the Book of Rates does not carry is drafted here — the
// container's files enumerated in the declared directory, hashed in
// place, measured to the byte — and sent as one model.propose,
// member-authenticated, to the hall. The founder blesses or refuses
// it; the draft carries none of the signature's authority.
//
// The lane is container-shaped by construction (the issue's rule: a
// proposal requires container + path — no declared-only,
// weights-less proposals). Only what the daemon can measure goes on
// the wire: names, sha256, sizes. The claimed quant and context
// come from the member's config and ride verbatim; the runtime
// gates police the claim, and the founder's queue renders the whole
// draft for the human decision.
//
// The trigger is the accepted catalog: when it links, and again
// whenever a catalog.update lands, every configured container lane
// whose id the catalog does not carry is drafted and sent — unless
// this run already proposed those exact bytes. A denied proposal
// (the catalog still missing the id) re-drafts only when the bytes
// change: the honest no is not a resend loop.
package propose

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/mcdonc/inferguild/guild/internal/verify"
	"github.com/mcdonc/inferguild/internal/catalog"
	"github.com/mcdonc/inferguild/protocol"
)

// Lane is one configured model's proposal lane: the engine config's
// hash lane (container + path, #89) plus the claimed serving facts
// the proposal carries.
type Lane struct {
	ID        string
	Container string
	Path      string
	Quant     string
	Context   int
}

// Sender sends one frame to the guildhall — the dialer's Propose.
type Sender func(*protocol.ModelPropose) error

// Cataloged reports the accepted catalog's entry for the id, and
// whether it carries one — verify.Store's read of its acceptance
// snapshot. The entry's claimed quant and context are the collapse
// guard's comparison (#206): an id cataloged at a different serving
// config is a collapsed variant, not a duplicate to skip silently.
type Cataloged func(model string) (protocol.ModelEntry, bool)

// Proposer drafts and sends proposals. One scan at a time (the
// hashes are the cost); CatalogChanged is the poke the store's
// acceptance calls.
type Proposer struct {
	lanes     []Lane
	engine    string // the engine family the proposal names
	cataloged Cataloged
	send      Sender
	hash      verify.HashFunc
	log       *slog.Logger

	mu      sync.Mutex
	running bool
	// proposed maps model id → the digest last proposed, the
	// resend guard: identical bytes are already in the founder's
	// queue (or refused), and re-sending them on every catalog
	// update would churn both ends for nothing.
	proposed map[string]string
}

// Config tunes a Proposer. Cataloged and Send are required; Hash
// defaults to verify.HashFile.
type Config struct {
	Lanes     []Lane
	Engine    string // the identity's family, e.g. "llama.cpp"
	Cataloged Cataloged
	Send      Sender
	Hash      verify.HashFunc
	Log       *slog.Logger // default: discard
}

// New builds a Proposer.
func New(cfg Config) *Proposer {
	if cfg.Hash == nil {
		cfg.Hash = verify.HashFile
	}
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}
	return &Proposer{
		lanes:     cfg.Lanes,
		engine:    cfg.Engine,
		cataloged: cfg.Cataloged,
		send:      cfg.Send,
		hash:      cfg.Hash,
		log:       cfg.Log,
		proposed:  make(map[string]string),
	}
}

// CatalogChanged reacts to an accepted catalog: every configured
// lane whose id is missing from it is measured and proposed. The
// scan runs off the caller's goroutine (the hub's read loop cannot
// wait out a multi-gigabyte hash) and one scan at a time — a poke
// landing mid-scan is absorbed; the scan's catalog is the one it
// started with, and the next accepted catalog pokes again.
func (p *Proposer) CatalogChanged() {
	p.mu.Lock()
	if p.running {
		p.mu.Unlock()
		return
	}
	p.running = true
	p.mu.Unlock()
	go func() {
		defer func() {
			p.mu.Lock()
			p.running = false
			p.mu.Unlock()
		}()
		p.scan()
	}()
}

// scan walks the lanes: skip the cataloged (reporting a collapsed
// variant, #206), skip the lane-less, measure the rest, send what
// measures clean.
func (p *Proposer) scan() {
	for i := range p.lanes {
		lane := &p.lanes[i]
		if entry, ok := p.cataloged(lane.ID); ok {
			// Collapse guard (#206): the id is in the Book of
			// Rates, so this lane is not proposed. Report a
			// variant that collapsed onto it instead of skipping
			// in silence.
			p.reportCollapse(entry, lane)
			continue
		}
		if lane.Container == "" || lane.Path == "" {
			// The issue's rule: container + path, no declared-only
			// proposals. A lane-less model is the declared rung —
			// its member asks the founder by hand if they want it
			// cataloged, and the queue never carries it.
			continue
		}
		if lane.Quant == "" || lane.Context <= 0 {
			p.log.Info(
				"model not proposed; the claimed serving facts are missing",
				"model", lane.ID,
				"reason",
				"a proposal carries quant and context verbatim (§11) — "+
					"name quant and context in the engine config",
			)
			continue
		}
		files, err := measureLane(lane, p.hash)
		if err != nil {
			p.log.Info(
				"model not proposed; the container does not measure",
				"model", lane.ID, "err", err,
			)
			continue
		}
		digest, _ := catalog.FilesDigest(files)
		p.mu.Lock()
		seen := p.proposed[lane.ID]
		p.mu.Unlock()
		if seen == digest {
			continue // the same draft is already queued or decided
		}
		prop := &protocol.ModelPropose{
			Model:     lane.ID,
			Container: lane.Container,
			Quant:     lane.Quant,
			Context:   lane.Context,
			Engine:    p.engine,
			Files:     files,
		}
		if err := protocol.ValidateModelPropose(prop); err != nil {
			// Near-unreachable: the builder enforces most of the shape
			// the validator checks — a marker-quant index naming an odd
			// shard, a zero-byte file, or a shard name with a separator
			// still refuses here — and the wire never carries an
			// unchecked frame.
			p.log.Info("model not proposed; the draft is malformed",
				"model", lane.ID, "err", err)
			continue
		}
		if err := p.send(prop); err != nil {
			// Offline, or the hall refused: the next accepted
			// catalog re-proposes. Nothing is remembered — the
			// digest guard must not swallow an unsent draft.
			p.log.Info("model proposal not sent", "model", lane.ID, "err", err)
			continue
		}
		p.mu.Lock()
		p.proposed[lane.ID] = digest
		p.mu.Unlock()
		p.log.Info(
			"model proposed to the guildhall",
			"model", lane.ID, "container", lane.Container,
			"quant", lane.Quant, "context", lane.Context,
			"files", len(files), "digest", digest,
		)
	}
}

// reportCollapse logs a lane the catalog already carries at a
// different serving config (#206). The lane is not proposed: its id
// belongs to a blessed entry. But when a serving word both sides
// state contradicts that entry's, the variant collapsed onto
// someone else's id, and the approval-time digest rule cannot see
// it: the same bytes at a different window hash identical. The
// journal reports the collision and both sets of facts, so the
// member can rename the lane to a fresh id carrying their context.
// The comparison is per stated word, the way checkWords and
// judgeWords compare (#147): quant folds case, context is exact.
// checkWords exempts container-carrying configs from the quant
// comparison — at the hash rung the bytes arbitrate — and the
// guard has no such exemption: a stale or multi-set entry word
// can draw rename advice the founder would resolve by correcting
// the word instead. The line is advisory; the lane is skipped
// either way.
// A lane stating no facts claims nothing to compare, and a lane
// matching the entry is a true duplicate: both skip quietly.
func (p *Proposer) reportCollapse(entry protocol.ModelEntry, lane *Lane) {
	quantDiffers := lane.Quant != "" && entry.Quant != "" &&
		!strings.EqualFold(lane.Quant, entry.Quant)
	contextDiffers := lane.Context > 0 && entry.Context > 0 &&
		lane.Context != entry.Context
	if !quantDiffers && !contextDiffers {
		return
	}
	p.log.Info(
		"model not proposed; the id is cataloged at a different serving config",
		"model", lane.ID,
		"cataloged_quant", entry.Quant,
		"cataloged_context", entry.Context,
		"lane_quant", lane.Quant,
		"lane_context", lane.Context,
		"reason", "rename the model id so it carries "+
			"this variant's serving facts",
	)
}

// measureLane enumerates and hashes one lane's container set: the
// files the declared directory holds for that format, in a stable
// order (a marker-quant format's quant config first, then the index,
// then shards sorted by name; single containers alone).
func measureLane(
	lane *Lane,
	hash verify.HashFunc,
) ([]protocol.ModelFile, error) {
	names, err := containerFiles(lane.Container, lane.Path)
	if err != nil {
		return nil, err
	}
	files := make([]protocol.ModelFile, 0, len(names))
	for _, name := range names {
		path := filepath.Join(lane.Path, name)
		st, err := os.Stat(path)
		if err != nil {
			return nil, fmt.Errorf("stat %s: %w", name, err)
		}
		sum, err := hash(path)
		if err != nil {
			return nil, fmt.Errorf("hash %s: %w", name, err)
		}
		files = append(files, protocol.ModelFile{
			Name:   name,
			SHA256: sum,
			Bytes:  st.Size(),
		})
	}
	return files, nil
}

// ContainerFiles names the files one container format's set is made
// of, as found in dir — the package's set detection, exported for
// the setup verbs (#148): locate and check run the same detection
// the proposal lane measures with, so what intake prints is what
// the lane will hash. Ambiguity refuses here exactly as it refuses
// in the lane: two gguf files in one directory name no single
// artifact.
func ContainerFiles(
	container, dir string,
) ([]string, error) {
	return containerFiles(container, dir)
}

// containerFiles names the files one container format's set is made
// of, as found in dir. The formats are the catalog's own (#89):
// gguf and rad are one container file; safetensors and exl2 are the
// index plus the shards it names, or a single bare shard; exl3 and
// nvfp4 lead with their quant config marker (#143). Ambiguity
// refuses: two gguf files in one directory name no single artifact,
// and the founder must never guess which.
func containerFiles(container, dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", dir, err)
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		names = append(names, e.Name())
	}
	sort.Strings(names)
	switch container {
	case protocol.ContainerGGUF:
		return oneOf(names, ".gguf", container, dir)
	case protocol.ContainerRad:
		return oneOf(names, ".rad", container, dir)
	case protocol.ContainerSafetensors, protocol.ContainerEXL2:
		return safetensorsSet(container, names, dir)
	case protocol.ContainerEXL3:
		return quantMarkerSet(protocol.MarkerEXL3, container, names, dir)
	case protocol.ContainerNVFP4:
		return quantMarkerSet(protocol.MarkerNVFP4, container, names, dir)
	default:
		return nil, fmt.Errorf(
			"container %q is not one of gguf, rad, safetensors, exl2, exl3, nvfp4",
			container,
		)
	}
}

// quantMarkerSet names the files one marker-quant set is made of:
// the format's quant config (the bytes that say how the shards
// decode), then the safetensors set beside it — the index plus the
// shards it names, or a single bare shard. A directory without the
// marker is a plain safetensors set: declare it safetensors, not a
// quant format.
func quantMarkerSet(
	marker, container string,
	names []string,
	dir string,
) ([]string, error) {
	hasMarker := false
	for _, n := range names {
		if n == marker {
			hasMarker = true
			break
		}
	}
	if !hasMarker {
		return nil, fmt.Errorf(
			"no %s in %s — a %s set carries the quant config; a directory "+
				"without one is a safetensors set",
			marker, dir, container,
		)
	}
	files, err := safetensorsSet(container, names, dir)
	if err != nil {
		return nil, err
	}
	return append([]string{marker}, files...), nil
}

// oneOf returns the directory's single file with that extension —
// zero or two is a refusal, not a guess.
func oneOf(names []string, ext, container, dir string) ([]string, error) {
	var found []string
	for _, n := range names {
		if strings.HasSuffix(strings.ToLower(n), ext) {
			found = append(found, n)
		}
	}
	switch len(found) {
	case 1:
		return found, nil
	case 0:
		return nil, fmt.Errorf(
			"no %s file in %s — a container set is measured from real files",
			container, dir,
		)
	default:
		return nil, fmt.Errorf(
			"%d %s files in %s — the lane names one container; which one "+
				"the engine loads is not guessable",
			len(found), container, dir,
		)
	}
}

// safetensorsIndex is the HF weight index's shard map: tensor name
// → shard file name.
type safetensorsIndex struct {
	WeightMap map[string]string `json:"weight_map"`
}

// safetensorsSet names the safetensors files one set is made of:
// the index plus the distinct shards it names (index first, the
// canonical order), or a single bare model.safetensors when no
// index exists. The container word names the declared lane in the
// errors — an exl2 lane's errors say exl2.
func safetensorsSet(
	container string,
	names []string,
	dir string,
) ([]string, error) {
	const indexName = "model.safetensors.index.json"
	hasIndex := false
	for _, n := range names {
		if n == indexName {
			hasIndex = true
			break
		}
	}
	if !hasIndex {
		return oneOf(names, ".safetensors", container, dir)
	}
	b, err := os.ReadFile(filepath.Join(dir, indexName))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", indexName, err)
	}
	var idx safetensorsIndex
	if err := json.Unmarshal(b, &idx); err != nil {
		return nil, fmt.Errorf("parse %s: %w", indexName, err)
	}
	if len(idx.WeightMap) == 0 {
		return nil, fmt.Errorf(
			"%s names no shards — an index's weight_map is the set",
			indexName,
		)
	}
	seen := make(map[string]bool, len(idx.WeightMap))
	out := []string{indexName}
	for _, shard := range idx.WeightMap {
		if seen[shard] {
			continue
		}
		seen[shard] = true
		found := false
		for _, n := range names {
			if n == shard {
				found = true
				break
			}
		}
		if !found {
			return nil, fmt.Errorf(
				"%s names shard %s and the directory does not hold it — "+
					"a set is measured whole",
				indexName, shard,
			)
		}
		out = append(out, shard)
	}
	sort.Strings(out[1:])
	return out, nil
}
