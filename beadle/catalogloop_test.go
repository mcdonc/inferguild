package main_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/beadle/internal/verify"
	"github.com/mcdonc/inferguild/internal/catalog"
	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/relay"
	"github.com/mcdonc/inferguild/protocol"
)

// catalogLoop is the test stand-in for the founder's half of the
// trust boundary (#43): a real guild key, a real signed catalog
// over a real (tiny) weights file, and the store pinned to the
// public half — the whole chain the beadle's gates read, with none
// of it faked. The weights are bytes that hash fast; the machinery
// is the point, not the model.
type catalogLoop struct {
	Store *verify.Store
	// hub.Config.Catalog: the signed snapshot, republished on change by the hub
	// itself
	Hub hub.Catalog
	// the relay's seams over the same snapshot (#42 pricing, #44 attestation)
	Rates relay.Catalog
	// the local file the external-engine lane hashes in place of a download
	Weights string
	Digest  string // the manifest digest the verified advertisement carries
}

// staticHubCatalog is the hub-side catalog service stand-in: one
// signed snapshot, forever — and the relay's seams over it, the
// pricing half (#42) and the attestation half (#44), so the e2e
// stack runs the real gates end to end.
type staticHubCatalog struct{ signed catalog.Signed }

func (c staticHubCatalog) Snapshot() (int, protocol.Catalog, string) {
	return c.signed.Version, c.signed.Catalog, c.signed.Signature
}

// Pricing answers the billing seam: the entry's halves at its
// tier's ceiling.
func (c staticHubCatalog) Pricing(
	model string,
) (protocol.Price, float64, bool) {
	for i := range c.signed.Catalog.Models {
		if c.signed.Catalog.Models[i].ID != model {
			continue
		}
		e := c.signed.Catalog.Models[i]
		t, _ := catalog.TierOf(e.TierMin)
		return e.Price, t.TokSMax, true
	}
	return protocol.Price{}, 0, false
}

// AssuranceMin answers the entry-minimum seam (#118): the entry's
// minimum routing rung, absent when the entry requires nothing.
func (c staticHubCatalog) AssuranceMin(model string) (string, bool) {
	for i := range c.signed.Catalog.Models {
		if c.signed.Catalog.Models[i].ID != model {
			continue
		}
		rung := c.signed.Catalog.Models[i].AssuranceMin
		return rung, rung != ""
	}
	return "", false
}

// Entries answers the models-list seam (#45): the signed snapshot's
// manifests, copied, in curation order.
func (c staticHubCatalog) Entries() []protocol.ModelEntry {
	out := make([]protocol.ModelEntry, len(c.signed.Catalog.Models))
	copy(out, c.signed.Catalog.Models)
	return out
}

func (c staticHubCatalog) Rate(model, rung string) (protocol.Price, bool) {
	for i := range c.signed.Catalog.Models {
		if c.signed.Catalog.Models[i].ID != model {
			continue
		}
		return c.signed.Catalog.Models[i].Rates.Override(rung)
	}
	return protocol.Price{}, false
}

// Advertised answers the attestation gate: the advertised digest is
// the signed manifest's, recomputed live.
func (c staticHubCatalog) Advertised(model, digest string) bool {
	for i := range c.signed.Catalog.Models {
		if c.signed.Catalog.Models[i].ID != model {
			continue
		}
		d, ok := catalog.ManifestDigest(&c.signed.Catalog.Models[i])
		return ok && strings.EqualFold(d, digest)
	}
	return false
}

// Floor answers the admission gate's seam (#62): the entry's
// tier's TokSMin, from the same signed snapshot.
func (c staticHubCatalog) Floor(model string) (float64, bool) {
	for i := range c.signed.Catalog.Models {
		if c.signed.Catalog.Models[i].ID == model {
			t, _ := catalog.TierOf(c.signed.Catalog.Models[i].TierMin)
			return t.TokSMin, true
		}
	}
	return 0, false
}

// ReasoningMin answers the relay's reasoning-budget seam (#114):
// the entry's hint, absent when it names none.
func (c staticHubCatalog) ReasoningMin(model string) (int, bool) {
	for i := range c.signed.Catalog.Models {
		if c.signed.Catalog.Models[i].ID != model {
			continue
		}
		h := c.signed.Catalog.Models[i].ReasoningMinTokens
		return h, h > 0
	}
	return 0, false
}

// newCatalogLoop mints the key, writes the weights, signs the
// catalog, and pre-accepts it in the store — the state a beadle
// reaches moments after its first catalog.update.
func newCatalogLoop(t *testing.T, modelID string) *catalogLoop {
	t.Helper()

	dir := t.TempDir()
	weights := filepath.Join(dir, modelID+".gguf")
	weightsBytes := []byte(
		"e2e weights — the hash is the verdict, not the bytes",
	)
	if err := os.WriteFile(weights, weightsBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(weightsBytes)

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pubDER, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	pubPath := filepath.Join(dir, "guild.pub")
	if err := os.WriteFile(
		pubPath,
		pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER}),
		0o644,
	); err != nil {
		t.Fatal(err)
	}

	entry := protocol.ModelEntry{
		ID:      modelID,
		Quant:   "q4_0",
		Context: 8192,
		Price:   protocol.Price{InPer1k: 1, OutPer1k: 2},
		TierMin: "t1",
		Files: []protocol.ModelFile{{
			Name:   modelID + ".gguf",
			SHA256: hex.EncodeToString(sum[:]),
			Bytes:  int64(len(weightsBytes)),
			URL:    "https://guildhall.example/w/" + modelID + ".gguf",
		}},
		Artifacts: []protocol.ArtifactSet{{
			Format: "gguf",
			Files: []protocol.ModelFile{{
				Name:   modelID + ".gguf",
				SHA256: hex.EncodeToString(sum[:]),
				Bytes:  int64(len(weightsBytes)),
			}},
		}},
	}
	signed, err := catalog.Sign(
		catalog.Document{Version: 1, Models: []protocol.ModelEntry{entry}},
		priv,
	)
	if err != nil {
		t.Fatal(err)
	}

	store, err := verify.New(verify.Config{
		KeyPath: pubPath,
		Models: []verify.ModelLoc{{
			ID:        modelID,
			Base:      dir,
			Container: "gguf",
		}},
		Log: slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatalf("verify.New: %v", err)
	}
	// SetCatalog enqueues; the worker's pass lands the verification.
	passes := store.Passes()
	if err := store.SetCatalog(
		signed.Version,
		signed.Catalog,
		signed.Signature,
	); err != nil {
		t.Fatalf("accept: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if !store.WaitPass(ctx, passes) {
		t.Fatal("the fixture's verification pass never landed")
	}
	digest, _, ok := store.Verified(modelID)
	if !ok {
		t.Fatal("the fixture catalog did not verify its model")
	}
	return &catalogLoop{
		Store:   store,
		Hub:     staticHubCatalog{signed},
		Rates:   staticHubCatalog{signed},
		Weights: weights,
		Digest:  digest,
	}
}
