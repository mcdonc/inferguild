package catalog_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/catalog"
	"github.com/mcdonc/inferguild/internal/testutil"
	"github.com/mcdonc/inferguild/protocol"
)

// The catalog's fault paths (issue #438): the key files' refusals,
// the NaN a founder can hand the canonical encoder, the watcher's
// loud refusals, and the defensive zero answers.

func TestKeyFilesRefuseBrokenInput(t *testing.T) {
	dir := t.TempDir()

	missing := filepath.Join(dir, "missing.pem")
	if _, err := catalog.LoadPrivateKey(missing); err == nil {
		t.Error("a missing private key loaded")
	}
	if _, err := catalog.LoadPublicKey(missing); err == nil {
		t.Error("a missing public key loaded")
	}

	garbage := filepath.Join(dir, "garbage.pem")
	if err := os.WriteFile(garbage, []byte("not pem"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := catalog.LoadPrivateKey(garbage); err == nil {
		t.Error("a garbage private key loaded")
	}
	if _, err := catalog.LoadPublicKey(garbage); err == nil {
		t.Error("a garbage public key loaded")
	}

	// A well-framed PEM whose body is not a key: the parse refuses.
	framed := filepath.Join(dir, "framed.pem")
	body := pem.EncodeToMemory(&pem.Block{
		Type: "PRIVATE KEY", Bytes: []byte("not a key"),
	})
	if err := os.WriteFile(framed, body, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := catalog.LoadPrivateKey(framed); err == nil {
		t.Error("a framed non-key loaded")
	}
	pubFramed := filepath.Join(dir, "framedpub.pem")
	pubBody := pem.EncodeToMemory(&pem.Block{
		Type: "PUBLIC KEY", Bytes: []byte("not a key"),
	})
	if err := os.WriteFile(pubFramed, pubBody, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := catalog.LoadPublicKey(pubFramed); err == nil {
		t.Error("a framed public non-key loaded")
	}

	// A valid PEM that is not an ed25519 key: a PKCS#8 RSA key.
	rsaPriv, rsaPub := rsaKeys(t)
	other := filepath.Join(dir, "other.pem")
	if err := os.WriteFile(other, rsaPriv, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := catalog.LoadPrivateKey(other); err == nil {
		t.Error("an RSA private key loaded as the guild key")
	}

	// A valid PKIX PEM that is not an ed25519 public key.
	otherPub := filepath.Join(dir, "otherpub.pem")
	if err := os.WriteFile(otherPub, rsaPub, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := catalog.LoadPublicKey(otherPub); err == nil {
		t.Error("an RSA public key loaded as the guild key")
	}
	if _, err := catalog.ParsePublicKey(rsaPub); err == nil {
		t.Error("an RSA public key parsed as the guild key")
	}

	// A file that stats but cannot read: the mode check passes at
	// 0600, the read refuses.
	secret := filepath.Join(dir, "secret.pem")
	if err := os.WriteFile(secret, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(secret, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(secret, 0o600) })
	if _, err := catalog.LoadPrivateKey(secret); err == nil {
		t.Error("an unreadable private key loaded")
	}
	if _, err := catalog.LoadPublicKey(secret); err == nil {
		t.Error("an unreadable public key loaded")
	}
}

// A real RSA key pair in the right PEM frames: the loader must
// refuse it for its TYPE, not its shape.
func rsaKeys(t *testing.T) (privPEM, pubPEM []byte) {
	t.Helper()
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(rsaKey)
	if err != nil {
		t.Fatal(err)
	}
	privPEM = pem.EncodeToMemory(
		&pem.Block{Type: "PRIVATE KEY", Bytes: der},
	)
	pubDER, err := x509.MarshalPKIXPublicKey(&rsaKey.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	pubPEM = pem.EncodeToMemory(
		&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER},
	)
	return privPEM, pubPEM
}

func TestKeygenRefusesATakenName(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "key.pem")
	if _, err := catalog.GenerateKey(path); err != nil {
		t.Fatalf("generate: %v", err)
	}
	if _, err := catalog.GenerateKey(path); err == nil {
		t.Fatal("a keygen over an existing file succeeded")
	}
	if _, err := catalog.GenerateKey(
		filepath.Join(dir, "gone", "key.pem"),
	); err == nil {
		t.Fatal("a keygen into a missing directory succeeded")
	}
}

// TestSignAndVerifyRefuseBrokenKeys pins the length checks: a key
// of the wrong size never signs or verifies.
func TestSignAndVerifyRefuseBrokenKeys(t *testing.T) {
	doc := catalog.Document{Version: 1}
	if _, err := catalog.Sign(doc, make([]byte, 10)); err == nil {
		t.Error("a short private key signed")
	}
	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	signed, err := catalog.Sign(doc, priv)
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	if err := catalog.Verify(signed, make([]byte, 10)); err == nil {
		t.Error("a short public key verified")
	}
	if err := catalog.VerifyChallenge(
		&protocol.ChallengeDispatch{}, make([]byte, 10),
	); err == nil {
		t.Error("a challenge verified against a short public key")
	}
}

// TestCanonicalRefusesNaN: the band ceiling and the logprobs are
// floats, and a NaN refuses at the canonical encode — the marshal
// the signature feeds on.
func TestCanonicalRefusesNaN(t *testing.T) {
	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	pub := priv.Public().(ed25519.PublicKey)

	doc := fixtureDoc(1)
	doc.Models[0].TokSCeiling = math.NaN()
	if _, err := catalog.Sign(doc, priv); err == nil {
		t.Error("a NaN band ceiling signed")
	}
	signed, err := catalog.Sign(fixtureDoc(1), priv)
	if err != nil {
		t.Fatal(err)
	}
	signed.Catalog.Models[0].TokSCeiling = math.NaN()
	if err := catalog.Verify(signed, pub); err == nil {
		t.Error("a NaN band ceiling verified")
	}
	// A NaN logprob in a probe refuses the canonical encode on both
	// the sign and the verify side.
	nan := math.NaN()
	nanProbe := protocol.ChallengeProbe{
		ID: "p1", Kind: protocol.ChallengeLogprob,
		Messages: []protocol.ChatMessage{{
			Role: "user", Content: json.RawMessage(`"hi"`),
		}},
		MaxTokens: 16, Temperature: &nan, TopLogprobs: 3,
	}
	if _, err := catalog.SignChallenge(
		&protocol.ChallengeDispatch{
			Challenge: "ch_01H", Model: "m",
			Probes: []protocol.ChallengeProbe{nanProbe},
		}, priv,
	); err == nil {
		t.Error("a NaN temperature signed")
	}
	if _, err := catalog.SignChallenge(
		challengeFixture(), make([]byte, 10),
	); err == nil {
		t.Error("a short key signed a challenge")
	}
	dispatch, err := catalog.SignChallenge(challengeFixture(), priv)
	if err != nil {
		t.Fatalf("sign a clean challenge: %v", err)
	}
	clean := challengeFixture()
	clean.Signature = dispatch
	if err := catalog.VerifyChallenge(clean, pub); err != nil {
		t.Fatalf("a clean challenge refused: %v", err)
	}
	tampered := *clean
	tampered.Signature = catalog.SigPrefix + "c2hvcnQ="
	if err := catalog.VerifyChallenge(&tampered, pub); err == nil {
		t.Error("a short challenge signature verified")
	}
	nanDispatch := *clean
	nanDispatch.Probes = append(
		[]protocol.ChallengeProbe(nil), nanProbe,
	)
	if err := catalog.VerifyChallenge(&nanDispatch, pub); err == nil {
		t.Error("a NaN temperature verified")
	}
}

// TestValidationRefusesAnOversizeProbe: a challenge reference's
// probe id has a length cap, and the validation names it.
func TestValidationRefusesAnOversizeProbe(t *testing.T) {
	doc := fixtureDoc(1)
	doc.Models[0].Challenge = &protocol.ChallengeSpec{
		References: []protocol.ChallengeReference{{
			Probe:    "oversize-" + string(make([]byte, protocol.MaxChallengeIDLen)),
			Logprobs: []float64{1},
		}},
	}
	if err := catalog.Validate(doc); err == nil {
		t.Error("an oversize probe id validated")
	}
}

// TestDefensiveZeroAnswers pins the guards a validated document
// cannot trip: a nil manifest and a challenge-free entry.
func TestDefensiveZeroAnswers(t *testing.T) {
	if d, ok := catalog.ManifestDigest(nil); ok || d != "" {
		t.Fatalf("ManifestDigest(nil) = %q, %v", d, ok)
	}
	if d, ok := catalog.FilesDigest(nil); ok || d != "" {
		t.Fatalf("FilesDigest(nil) = %q, %v", d, ok)
	}
	s, _, _ := openFixture(t, 9)
	if _, ok := s.Rate("no-such-model",
		protocol.AssuranceChallengeVerified); ok {
		t.Fatal("an unknown model answered a rate")
	}
	if _, ok := s.Rate("mock-8b-q4",
		protocol.AssuranceChallengeVerified); ok {
		t.Fatal("a model without an override answered a rate")
	}
	if _, ok := s.References("mock-8b-q4"); ok {
		t.Fatal("a model without a challenge answered references")
	}
}

// TestWatchRefusesABrokenTree pins the watcher's loud refusals: a
// deleted file fails the stat, and a corrupt file fails the
// reload — the last snapshot stands either way.
func TestWatchRefusesABrokenTree(t *testing.T) {
	s, path, _ := openFixture(t, 11)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.Run(ctx)

	if err := os.Remove(path); err != nil {
		t.Fatalf("remove: %v", err)
	}
	// The window in which a deleted file would have moved the
	// version: the watcher's stat fails, the last snapshot stands.
	time.Sleep(50 * time.Millisecond)
	if v, _, _ := s.Snapshot(); v != 11 {
		t.Fatalf("version after a deleted file = %d, want 11", v)
	}

	writeCatalog(t, path, 12)
	testutil.Poll(t, "the rewritten catalog to land", 2*time.Second,
		func() bool {
			v, _, _ := s.Snapshot()
			return v == 12
		})
	if v, _, _ := s.Snapshot(); v != 12 {
		t.Fatalf("version after a rewrite = %d, want 12", v)
	}

	if err := os.WriteFile(path, []byte("not json"), 0o600); err != nil {
		t.Fatalf("corrupt: %v", err)
	}
	// The window in which a corrupt file would have moved the
	// version: the reload refuses, the last snapshot stands.
	time.Sleep(50 * time.Millisecond)
	if v, _, _ := s.Snapshot(); v != 12 {
		t.Fatalf("version after a corrupt file = %d, want 12", v)
	}
}

// TestSnapshotDeepCopiesRates pins the copy: a caller mutating a
// snapshot's overrides leaves the held catalog's prices alone.
func TestSnapshotDeepCopiesRates(t *testing.T) {
	s, _, _ := openFixture(t, 13)
	_, cat, _ := s.Snapshot()
	if len(cat.Models) != 1 {
		t.Fatalf("snapshot holds %d models", len(cat.Models))
	}
	cat.Models[0].Files[0].Name = "mutated"
	_, fresh, _ := s.Snapshot()
	if fresh.Models[0].Files[0].Name == "mutated" {
		t.Fatal("the snapshot's file list aliases the held catalog")
	}
}

// TestSmallestTierFallsBackToTheTop: a need beyond every band
// reads the top class, whose ceiling is open.
func TestSmallestTierFallsBackToTheTop(t *testing.T) {
	got := catalog.SmallestTierFor(1 << 40)
	want, ok := catalog.TierOf("t5")
	if !ok || got != want {
		t.Fatalf("SmallestTierFor(huge) = %v, want %v", got, want)
	}
}

// TestReloadRefusesADeletedFile: the stat fails and the held
// snapshot stands.
func TestReloadRefusesADeletedFile(t *testing.T) {
	s, path, _ := openFixture(t, 21)

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.Reload(); ok || err == nil {
		t.Fatalf("Reload after a delete = %v, %v", ok, err)
	}
	if v, _, _ := s.Snapshot(); v != 21 {
		t.Fatalf("version after the refusal = %d, want 21", v)
	}
}

// TestSnapshotDeepCopiesOverrides pins the pointer copies: a
// caller mutating a snapshot's rate overrides leaves the held
// catalog's prices alone.
func TestSnapshotDeepCopiesOverrides(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "catalog.json")
	keyPath := filepath.Join(dir, "key.pem")
	doc := fixtureDoc(1)
	doc.Models[0].Rates = &protocol.EntryRates{
		Challenge: &protocol.Price{InPer1k: 5, OutPer1k: 10},
		Hash:      &protocol.Price{InPer1k: 6, OutPer1k: 12},
	}
	b, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := catalog.GenerateKey(keyPath); err != nil {
		t.Fatal(err)
	}
	s, err := catalog.Open(
		catalog.Config{Path: path, KeyPath: keyPath},
	)
	if err != nil {
		t.Fatal(err)
	}

	_, cat, _ := s.Snapshot()
	if cat.Models[0].Rates == nil ||
		cat.Models[0].Rates.Challenge == nil ||
		cat.Models[0].Rates.Hash == nil {
		t.Fatal("the snapshot dropped the entry's rate overrides")
	}
	*cat.Models[0].Rates.Challenge = protocol.Price{}
	*cat.Models[0].Rates.Hash = protocol.Price{}

	if p, ok := s.Rate(
		"mock-8b-q4", protocol.AssuranceChallengeVerified,
	); !ok || p != (protocol.Price{InPer1k: 5, OutPer1k: 10}) {
		t.Fatalf("the snapshot's mutation reached the held rate: %v", p)
	}
	if p, ok := s.Rate(
		"mock-8b-q4", protocol.AssuranceHashVerified,
	); !ok || p != (protocol.Price{InPer1k: 6, OutPer1k: 12}) {
		t.Fatalf("the snapshot's mutation reached the held rate: %v", p)
	}
}
