package verify_test

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"

	"github.com/mcdonc/inferguild/internal/catalog"
	"github.com/mcdonc/inferguild/protocol"
)

// oldEntry is the pre-collapse manifest shape (#536): the fields the
// new struct dropped — assurance_min and rates.hash — beside the ones
// it kept, artifacts included: the field stays on the wire struct,
// never populated, so the canonical bytes do not move. Marshaling
// through it reproduces the canonical bytes an old hall signed, in
// the old field order.
type oldEntry struct {
	ID           string                 `json:"id"`
	Quant        string                 `json:"quant"`
	Context      int                    `json:"context"`
	Price        protocol.Price         `json:"price"`
	TierMin      string                 `json:"tier_min"`
	Files        []protocol.ModelFile   `json:"files"`
	Artifacts    []protocol.ArtifactSet `json:"artifacts,omitempty"`
	Rates        *oldRates              `json:"rates,omitempty"`
	AssuranceMin string                 `json:"assurance_min,omitempty"`
}

type oldRates struct {
	Challenge *protocol.Price `json:"challenge,omitempty"`
	Hash      *protocol.Price `json:"hash,omitempty"`
}

type oldDoc struct {
	CatalogVersion int        `json:"catalog_version"`
	Catalog        oldCatalog `json:"catalog"`
}

type oldCatalog struct {
	Models []oldEntry `json:"models"`
}

// oldShapeBody re-marshals entries through the old struct and returns
// the bytes an old hall signed over.
func oldShapeBody(version int, entries []protocol.ModelEntry) []byte {
	models := make([]oldEntry, len(entries))
	for i := range entries {
		b, err := json.Marshal(entries[i])
		if err != nil {
			panic(err)
		}
		if err := json.Unmarshal(b, &models[i]); err != nil {
			panic(err)
		}
	}
	b, err := json.Marshal(oldDoc{
		CatalogVersion: version,
		Catalog:        oldCatalog{Models: models},
	})
	if err != nil {
		panic(err)
	}
	return b
}

func legacyFiles() []protocol.ModelFile {
	return []protocol.ModelFile{{
		Name:   "mock-8b-q4.gguf",
		SHA256: strings.Repeat("9f2c", 16),
		Bytes:  1048576,
		URL:    "https://guildhall.example/w/mock-8b-q4.gguf",
	}}
}

// TestStoreRefusesOldShapeCatalog pins the transition window at the
// daemon's door (#536, #542): an old hall's body — files populated,
// signed over the pre-collapse canonical bytes — is refused whole by
// SetCatalog, loud. The "catalog refused" warning names the strip,
// and the previously accepted catalog stays in force. The window
// closes when the hall upgrades: the next files-less snapshot
// verifies and the model serves again.
func TestStoreRefusesOldShapeCatalog(t *testing.T) {
	var logBuf bytes.Buffer
	f := newFixtureWithLog(t, slog.New(slog.NewTextHandler(&logBuf, nil)))

	if err := f.accept(1, f.entries); err != nil {
		t.Fatalf("accept the good catalog: %v", err)
	}

	oldEntries := deepCopyEntries(f.entries)
	oldEntries[0].Files = legacyFiles()
	cat := protocol.Catalog{Models: oldEntries}
	sig := catalog.SigPrefix + base64.StdEncoding.EncodeToString(
		ed25519.Sign(f.priv, oldShapeBody(2, oldEntries)),
	)

	logBuf.Reset()
	err := f.store.SetCatalog(2, cat, sig)
	if err == nil || !strings.Contains(err.Error(), "strip the files block") {
		t.Fatalf(
			"an old-shape catalog was accepted or refused without naming "+
				"the strip: %v",
			err,
		)
	}
	line := logBuf.String()
	if !strings.Contains(line, "catalog refused") {
		t.Fatalf("the refusal was not logged: %q", line)
	}
	if !strings.Contains(line, "strip the files block") {
		t.Fatalf("the logged refusal does not name the fix: %q", line)
	}

	if _, ok := f.store.Cataloged("mock-8b-q4"); !ok {
		t.Fatal("the refused catalog displaced the accepted entry")
	}
	if !f.store.Verified("mock-8b-q4") {
		t.Fatal("the refused catalog unverified the accepted model")
	}

	if err := f.accept(3, f.entries); err != nil {
		t.Fatalf("the upgraded hall's catalog was not accepted: %v", err)
	}
	if !f.store.Verified("mock-8b-q4") {
		t.Fatal("the model does not serve again after the hall upgrades")
	}
}

// TestStoreRefusesOldSignatureOverDroppedFields pins the signature
// half of the window (#536, #542): an old hall signs over bytes
// carrying assurance_min and rates.hash. The new struct holds neither
// field, so the decoded frame re-canonicalizes to different bytes and
// the signature check fails — the catalog is refused whole, and the
// accepted one stays in force.
func TestStoreRefusesOldSignatureOverDroppedFields(t *testing.T) {
	var logBuf bytes.Buffer
	f := newFixtureWithLog(t, slog.New(slog.NewTextHandler(&logBuf, nil)))

	if err := f.accept(1, f.entries); err != nil {
		t.Fatalf("accept the good catalog: %v", err)
	}

	oldEntries := deepCopyEntries(f.entries)
	oldEntries[0].Files = legacyFiles()
	oldEntries[0].Rates = &protocol.EntryRates{
		Challenge: &protocol.Price{InPer1k: 3, OutPer1k: 6},
	}
	// What the new daemon decodes: files survive (the field stays on
	// the struct), assurance_min and rates.hash are gone.
	cat := protocol.Catalog{Models: oldEntries}

	// What the old hall signed: the same body through the old struct,
	// with the dropped fields populated, in the old field order.
	models := make([]oldEntry, len(oldEntries))
	for i := range oldEntries {
		b, err := json.Marshal(oldEntries[i])
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(b, &models[i]); err != nil {
			t.Fatal(err)
		}
		models[i].AssuranceMin = protocol.AssuranceLegacyHashVerified
		models[i].Rates = &oldRates{
			Challenge: &protocol.Price{InPer1k: 3, OutPer1k: 6},
			Hash:      &protocol.Price{InPer1k: 2, OutPer1k: 4},
		}
	}
	oldBytes, err := json.Marshal(oldDoc{
		CatalogVersion: 2,
		Catalog:        oldCatalog{Models: models},
	})
	if err != nil {
		t.Fatal(err)
	}
	sig := catalog.SigPrefix + base64.StdEncoding.EncodeToString(
		ed25519.Sign(f.priv, oldBytes),
	)

	logBuf.Reset()
	err = f.store.SetCatalog(2, cat, sig)
	if err == nil || !strings.Contains(err.Error(), "signature does not verify") {
		t.Fatalf(
			"the old signature over dropped fields was accepted or refused "+
				"without the signature check failing: %v",
			err,
		)
	}
	if line := logBuf.String(); !strings.Contains(line, "catalog refused") {
		t.Fatalf("the refusal was not logged: %q", line)
	}
	if _, ok := f.store.Cataloged("mock-8b-q4"); !ok {
		t.Fatal("the refused catalog displaced the accepted entry")
	}
	if !f.store.Verified("mock-8b-q4") {
		t.Fatal("the refused catalog unverified the accepted model")
	}
}
