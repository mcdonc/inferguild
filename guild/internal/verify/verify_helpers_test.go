package verify_test

import (
	"crypto/ed25519"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"log/slog"
	"testing"

	"github.com/mcdonc/inferguild/internal/catalog"
	"github.com/mcdonc/inferguild/protocol"
)

func (f *fixture) mustSign(
	version int,
	entries []protocol.ModelEntry,
) catalog.Signed {
	return f.mustSignWith(version, entries, f.priv)
}

func (f *fixture) mustSignWith(
	version int,
	entries []protocol.ModelEntry,
	key ed25519.PrivateKey,
) catalog.Signed {
	signed, err := catalog.Sign(
		catalog.Document{Version: version, Models: entries},
		key,
	)
	if err != nil {
		f.t.Fatalf("catalog.Sign: %v", err)
	}
	return signed
}

func deepCopyEntries(in []protocol.ModelEntry) []protocol.ModelEntry {
	b, err := json.Marshal(in)
	if err != nil {
		panic(err)
	}
	var out []protocol.ModelEntry
	if err := json.Unmarshal(b, &out); err != nil {
		panic(err)
	}
	return out
}

func publicPEM(t *testing.T, pub ed25519.PublicKey) []byte {
	t.Helper()
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})
}

func discardLogger() *slog.Logger { return slog.New(slog.DiscardHandler) }
