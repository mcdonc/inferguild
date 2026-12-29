// Package propose is the daemon's half of the catalog intake
// (PROTOCOL.md §11, issue #119): a model the member's engine serves
// but the Book of Rates does not carry is drafted here — the
// container's files enumerated in the declared directory, hashed in
// place, measured to the byte — and sent as one model.propose,
// member-authenticated, to the hall. The founder blesses or refuses
// it; the draft carries none of the signature's authority.
//
// The hash lane is container-shaped by construction: a proposal
// names the container and path, and only what the daemon can
// measure goes on the wire: names, sha256, sizes. The declared
// (appliance) lane (#481) is the exception: it names no container
// and no path, and the draft carries the declared facts and no
// files. The claimed quant and context come from the member's
// config and ride verbatim; the runtime gates police the claim,
// and the founder's queue renders the whole draft for the human
// decision.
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
	// File names the one container inside Path when the directory
	// holds several of the format (#421): a member swapping models
	// keeps the old weights on disk, and the lane measures the
	// named file only. Empty keeps the exactly-one rule.
	File    string
	Quant   string
	Context int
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
		if lane.Container == "" && lane.Path == "" {
			// The declared (appliance) lane (#481): there is no local
			// artifact, so nothing is measured. The proposal carries
			// the declared facts and no files.
			p.proposeDeclared(lane)
			continue
		}
		if lane.Container == "" || lane.Path == "" {
			// A half lane is not a shape a valid config holds.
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

// proposeDeclared drafts and sends one declared (appliance) lane's
// proposal (#481). There is no local artifact, so nothing is
// measured. The proposal carries the declared facts and no files.
// The absence of files is the appliance provenance the founder sees.
func (p *Proposer) proposeDeclared(lane *Lane) {
	if lane.Quant == "" || lane.Context <= 0 {
		p.log.Info(
			"model not proposed; the claimed serving facts are missing",
			"model", lane.ID,
			"reason",
			"a proposal carries quant and context verbatim (§11) — "+
				"name quant and context in the engine config",
		)
		return
	}
	digest := declaredDigest(lane)
	p.mu.Lock()
	seen := p.proposed[lane.ID]
	p.mu.Unlock()
	if seen == digest {
		return // the same draft is already queued or decided
	}
	prop := &protocol.ModelPropose{
		Model:   lane.ID,
		Quant:   lane.Quant,
		Context: lane.Context,
		Engine:  p.engine,
	}
	if err := protocol.ValidateModelPropose(prop); err != nil {
		p.log.Info("model not proposed; the draft is malformed",
			"model", lane.ID, "err", err)
		return
	}
	if err := p.send(prop); err != nil {
		// Offline, or the hall refused: the next accepted catalog
		// re-proposes. Nothing is remembered — the guard must not
		// swallow an unsent draft.
		p.log.Info("model proposal not sent", "model", lane.ID, "err", err)
		return
	}
	p.mu.Lock()
	p.proposed[lane.ID] = digest
	p.mu.Unlock()
	p.log.Info(
		"model proposed to the guildhall",
		"model", lane.ID,
		"quant", lane.Quant, "context", lane.Context,
		"files", 0, "declared", true,
	)
}

// declaredDigest is the declared lane's resend guard. A declared
// proposal has no byte digest, so the guard keys on the declared
// facts instead. When quant or context changes the digest changes,
// and the lane proposes again.
func declaredDigest(lane *Lane) string {
	return fmt.Sprintf("declared:%s:%d", lane.Quant, lane.Context)
}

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

func measureLane(
	lane *Lane,
	hash verify.HashFunc,
) ([]protocol.ModelFile, error) {
	names, err := containerFiles(lane.Container, lane.Path, lane.File)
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
	return containerFiles(container, dir, "")
}

// ContainerFilesNamed is ContainerFiles with the member's named
// container (#421): file names one file inside dir, resolving the
// ambiguity of a directory holding several of the format. A file
// that is not a candidate of the format refuses, as does a
// directory that does not hold it.
func ContainerFilesNamed(
	container, dir, file string,
) ([]string, error) {
	return containerFiles(container, dir, file)
}

func containerFiles(container, dir, file string) ([]string, error) {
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
		return oneOf(names, ".gguf", container, dir, file)
	case protocol.ContainerRad:
		return oneOf(names, ".rad", container, dir, file)
	case protocol.ContainerSafetensors, protocol.ContainerEXL2:
		return safetensorsSet(container, names, dir, file)
	case protocol.ContainerEXL3:
		return quantMarkerSet(protocol.MarkerEXL3, container, names, dir, file)
	case protocol.ContainerNVFP4:
		return quantMarkerSet(protocol.MarkerNVFP4, container, names, dir, file)
	default:
		return nil, fmt.Errorf(
			"container %q is not one of gguf, rad, safetensors, exl2, exl3, nvfp4",
			container,
		)
	}
}

func quantMarkerSet(
	marker, container string,
	names []string,
	dir, file string,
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
	files, err := safetensorsSet(container, names, dir, file)
	if err != nil {
		return nil, err
	}
	return append([]string{marker}, files...), nil
}

func oneOf(
	names []string, ext, container, dir, file string,
) ([]string, error) {
	var found []string
	for _, n := range names {
		if strings.HasSuffix(strings.ToLower(n), ext) {
			found = append(found, n)
		}
	}
	if file != "" {
		// The member named the container (#421). It must be a
		// bare file name inside the directory, and one of the
		// format's candidates.
		if err := protocol.ValidateShardName(file); err != nil {
			return nil, fmt.Errorf(
				"--file %q names a file inside %s, not a path: %w",
				file, dir, err)
		}
		for _, n := range found {
			if n == file {
				return []string{file}, nil
			}
		}
		return nil, fmt.Errorf(
			"--file %q is not a %s file in %s — name the container the "+
				"engine loads, one of: %s",
			file, container, dir, strings.Join(found, ", "))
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
				"the engine loads is not guessable — name it with --file "+
				"<name> (setup write, setup check), or point --path at a "+
				"directory holding only that container",
			len(found), container, dir,
		)
	}
}

// safetensorsIndex is the HF weight index's shard map: tensor name
// → shard file name.
type safetensorsIndex struct {
	WeightMap map[string]string `json:"weight_map"`
}

func safetensorsSet(
	container string,
	names []string,
	dir, file string,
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
		return oneOf(names, ".safetensors", container, dir, file)
	}
	if file != "" {
		// The index names the whole set; a --file would claim a
		// selection the set does not make (#421).
		return nil, fmt.Errorf(
			"--file %q does not apply in %s — %s names the set's "+
				"shards, and the set is measured whole",
			file, dir, indexName)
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
