package verify

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"

	"github.com/mcdonc/inferguild/internal/atomicfile"
)

// stampFileVersion is the on-disk shape's version. A file at any
// other version is ignored, not migrated: the stamps are a cache,
// and a cache that does not load is a miss.
const stampFileVersion = 1

// stampFile is the persisted stamp cache: the verified stamps per
// model. The wire form exists because verification and fileStamp
// are unexported; the fields are the six the kernel identity
// carries, and a stamp that does not round-trip exactly is a miss
// by construction.
type stampFile struct {
	Version int                   `json:"version"`
	Models  map[string]stampModel `json:"models"`
}

type stampModel struct {
	Digest    string       `json:"digest"`
	Assurance string       `json:"assurance"`
	Stamps    []stampEntry `json:"stamps"`
}

type stampEntry struct {
	Path  string `json:"path"`
	Ino   uint64 `json:"ino"`
	Ctime int64  `json:"ctime"`
	Size  int64  `json:"size"`
	Mtime int64  `json:"mtime"`
	Want  string `json:"want"`
}

func readStampFile(path string) (map[string]verification, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var doc stampFile
	if err := json.Unmarshal(b, &doc); err != nil {
		return nil, fmt.Errorf("stamp file: %w", err)
	}
	if doc.Version != stampFileVersion {
		return nil, fmt.Errorf(
			"stamp file version %d, want %d", doc.Version, stampFileVersion,
		)
	}
	out := make(map[string]verification, len(doc.Models))
	for id, m := range doc.Models {
		v := verification{digest: m.Digest, assurance: m.Assurance}
		for _, e := range m.Stamps {
			v.stamps = append(v.stamps, fileStamp{
				path:  e.Path,
				ino:   e.Ino,
				ctime: e.Ctime,
				size:  e.Size,
				mtime: e.Mtime,
				want:  e.Want,
			})
		}
		out[id] = v
	}
	return out, nil
}

func (s *Store) loadStamps() {
	loaded, err := readStampFile(s.cfg.StampPath)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			s.log.Warn("stamp cache not loaded; the first pass will re-hash",
				"path", s.cfg.StampPath, "err", err)
		}
		return
	}
	s.loaded = loaded
	if len(loaded) > 0 {
		s.log.Info("stamp cache loaded",
			"path", s.cfg.StampPath, "models", len(loaded))
	}
}

// persistStamps banks the pass's verified stamps to StampPath so
// the next lifetime's first pass cache-hits them (#308). A model
// the pass refused keeps its banked entry: a refusal is often
// transient — a stat that failed, a catalog entry about to be
// corrected — and wiping good stamps would cost the next restart
// the full re-hash this issue exists to remove. A kept stamp can
// never falsely hit: a cache hit requires the file's current
// kernel identity and the current manifest's hash, so the kept
// entry only fires while the claim is still true. The write is
// best-effort: a failure costs the next restart its re-hash, never
// the pass that just landed — the verified set is already in memory
// and serving. The file is atomic and 0600, the shape the
// credential files use: the stamps attest bytes, and a
// world-writable attestation cache is a forgery surface.
func (s *Store) persistStamps(verified map[string]verification) {
	if s.cfg.StampPath == "" {
		return
	}
	// The lock is held across the whole write, and Close flips
	// closed under the same lock: a write in flight finishes
	// before Close returns, and no write starts after it. The
	// stamp file never appears in a state dir the daemon has
	// left (#478).
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	prior, perr := readStampFile(s.cfg.StampPath)
	if perr != nil && !errors.Is(perr, os.ErrNotExist) {
		// The bank cannot merge what it cannot read. The write
		// still proceeds — it repairs the file — but a refused
		// model's kept entry may be lost, and the operator hears
		// it rather than finding out at the next restart.
		s.log.Warn("stamp cache prior unreadable; merge skipped",
			"path", s.cfg.StampPath, "err", perr)
	}
	models := make(map[string]stampModel, len(s.cfg.Models))
	for _, loc := range s.cfg.Models {
		v, ok := verified[loc.ID]
		if !ok {
			// Refused this pass: keep what was banked, if anything.
			v, ok = prior[loc.ID]
			if !ok {
				continue
			}
		}
		m := stampModel{Digest: v.digest, Assurance: v.assurance}
		for _, st := range v.stamps {
			m.Stamps = append(m.Stamps, stampEntry{
				Path:  st.path,
				Ino:   st.ino,
				Ctime: st.ctime,
				Size:  st.size,
				Mtime: st.mtime,
				Want:  st.want,
			})
		}
		models[loc.ID] = m
	}
	doc := stampFile{Version: stampFileVersion, Models: models}
	b, err := json.Marshal(doc)
	if err != nil {
		s.log.Warn("stamp cache not persisted; the next restart will re-hash",
			"path", s.cfg.StampPath, "err", err)
		return
	}
	if err := atomicfile.WriteMode(s.cfg.StampPath, b, 0o600); err != nil {
		s.log.Warn("stamp cache not persisted; the next restart will re-hash",
			"path", s.cfg.StampPath, "err", err)
	}
}
