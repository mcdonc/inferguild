package verify_test

import (
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"log/slog"
	"os"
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

func flipHexByte(s string) string {
	if s == "" {
		return "ff"
	}
	first := s[0]
	if first == '0' {
		return "1" + s[1:]
	}
	return "0" + s[1:]
}

func publicPEM(t *testing.T, pub ed25519.PublicKey) []byte {
	t.Helper()
	// The guildhall's keygen prints the PKIX PEM; the fixture writes
	// the same shape the catalog loader expects (PUBLIC KEY block,
	// PKIX bytes).
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})
}

func verifyHash(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

func discardLogger() *slog.Logger { return slog.New(slog.DiscardHandler) }
