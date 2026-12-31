package main_test

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/mcdonc/inferguild/guild/internal/verify"
	"github.com/mcdonc/inferguild/internal/catalog"
	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/relay"
	"github.com/mcdonc/inferguild/protocol"
)

type catalogLoop struct {
	Store *verify.Store

	// hub.Config.Catalog: the signed snapshot, republished on change by the hub
	// itself
	Hub hub.Catalog

	Rates relay.Catalog
}

type staticHubCatalog struct{ signed catalog.Signed }

func (c staticHubCatalog) Snapshot() (int, protocol.Catalog, string) {
	return c.signed.Version, c.signed.Catalog, c.signed.Signature
}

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

func (c staticHubCatalog) Floor(model string) (float64, bool) {
	for i := range c.signed.Catalog.Models {
		if c.signed.Catalog.Models[i].ID == model {
			t, _ := catalog.TierOf(c.signed.Catalog.Models[i].TierMin)
			return t.TokSMin, true
		}
	}
	return 0, false
}

func newCatalogLoop(t *testing.T) *catalogLoop {
	t.Helper()
	// Every lane serves the same mock model; the per-file model
	// constants name it, the helper just builds its catalog. The
	// entry carries no bytes (#536): the declared facts are the
	// whole manifest.
	const modelID = "mock-8b-q4"

	dir := t.TempDir()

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
			ID: modelID,
		}},
		Log: slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatalf("verify.New: %v", err)
	}

	if err := store.SetCatalog(
		signed.Version,
		signed.Catalog,
		signed.Signature,
	); err != nil {
		t.Fatalf("accept: %v", err)
	}
	if !store.Verified(modelID) {
		t.Fatal("the fixture catalog did not verify its model")
	}
	return &catalogLoop{
		Store: store,
		Hub:   staticHubCatalog{signed},
		Rates: staticHubCatalog{signed},
	}
}
