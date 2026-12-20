package main

// The accepted catalog's file half: the signed snapshot the daemon
// persists when one lands, and the setup verbs read back (#148).
// The catalog is the guild's public price list — the daemon has
// already verified its signature against the pinned key before
// anything is written here — so the file is 0644 public data, not a
// bearer secret, and the RAM-only discipline (#23) is untouched: no
// prompt, no job, no token ever reaches it.
//
// The read side verifies nothing, on purpose, and the threat model
// is named: anyone who can rewrite catalog.json can also rewrite
// engine.json directly, which is strictly more powerful — the file
// is member-owned configuration, not a trust anchor. What a tampered
// snapshot can do is limited to the comparison's *advice*: it can
// bless wrong facts at intake (catalog_check "matched" on a lie),
// but the serving gates still arbitrate against the snapshot the
// daemon verified in memory — the hash lane refuses wrong bytes,
// and #147's future word gate compares against the accepted entry,
// not this file. The damage is a delayed false green, never a
// bypass; re-accepting a catalog (the next catalog.update) rewrites
// the file from verified bytes.
//
// The file is the setup verbs' bridge to "once linked": `setup
// write` compares a model's claimed facts against the accepted
// entry whether or not the daemon is running right now, which is
// exactly the first-install flow (intake runs before `beadle`
// starts). Manual dev mode has no state dir and so no file — the
// verbs say so and skip the comparison.

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/mcdonc/inferguild/internal/atomicfile"
	"github.com/mcdonc/inferguild/protocol"
)

// catalogFileName is the accepted snapshot's file name inside the
// state dir.
const catalogFileName = "catalog.json"

// persistedCatalog is the file's whole shape: the accepted
// snapshot's version, signature, and model list — the same fields
// the wire's catalog.update carries, minus the envelope.
type persistedCatalog struct {
	CatalogVersion int              `json:"catalog_version"`
	Signature      string           `json:"signature"`
	Catalog        protocol.Catalog `json:"catalog"`
}

// persistCatalog writes the accepted snapshot into the state dir,
// atomically, in the mode the catalog's publicity earns (0644). An
// empty state dir (manual dev mode) persists nothing — the verbs
// read a missing file as "not linked", never as an error.
func persistCatalog(
	stateDir string,
	version int,
	cat protocol.Catalog,
	signature string,
) error {
	if stateDir == "" {
		return nil
	}
	b, err := json.MarshalIndent(persistedCatalog{
		CatalogVersion: version,
		Signature:      signature,
		Catalog:        cat,
	}, "", "  ")
	if err != nil {
		return fmt.Errorf("catalog file: %w", err)
	}
	path := filepath.Join(stateDir, catalogFileName)
	if err := atomicfile.WriteMode(path, b, 0o644); err != nil {
		return fmt.Errorf("catalog file: %w", err)
	}
	return nil
}

// readPersistedCatalog loads the state dir's accepted snapshot.
// A missing file is "not linked yet": ok is false, err is nil.
// A file that exists but does not parse is a real error — a hand
// edit or a truncated write must not pass as an absent catalog.
func readPersistedCatalog(stateDir string) (*persistedCatalog, bool, error) {
	if stateDir == "" {
		return nil, false, nil
	}
	b, err := os.ReadFile(filepath.Join(stateDir, catalogFileName))
	if os.IsNotExist(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("read catalog file: %w", err)
	}
	var pc persistedCatalog
	if err := json.Unmarshal(b, &pc); err != nil {
		return nil, false, fmt.Errorf(
			"parse %s: %w — restore it by restarting the daemon while linked",
			catalogFileName, err,
		)
	}
	return &pc, true, nil
}

// entryByID returns the persisted catalog's entry for model, if
// it carries one.
func (pc *persistedCatalog) entryByID(
	model string,
) (protocol.ModelEntry, bool) {
	for i := range pc.Catalog.Models {
		if pc.Catalog.Models[i].ID == model {
			return pc.Catalog.Models[i], true
		}
	}
	return protocol.ModelEntry{}, false
}

// artifactSet returns the entry's set in the named container format,
// if the entry carries one.
func artifactSet(
	e protocol.ModelEntry,
	container string,
) (protocol.ArtifactSet, bool) {
	for i := range e.Artifacts {
		if e.Artifacts[i].Format == container {
			return e.Artifacts[i], true
		}
	}
	return protocol.ArtifactSet{}, false
}
