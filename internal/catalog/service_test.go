package catalog_test

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/catalog"
	"github.com/mcdonc/inferguild/protocol"
)

// openFixture writes a catalog file and key into a temp dir, opens
// a Service over them, and returns the service, the file's path,
// and the public half of the generated key (for verifying what the
// service publishes). version starts the document at v.
func openFixture(t *testing.T, v int) (*catalog.Service, string, []byte) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "catalog.json")
	keyPath := filepath.Join(dir, "key.pem")
	writeCatalog(t, path, v)
	pubPEM, err := catalog.GenerateKey(keyPath)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	s, err := catalog.Open(
		catalog.Config{
			Path:          path,
			KeyPath:       keyPath,
			WatchInterval: 5 * time.Millisecond,
		},
	)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	return s, path, pubPEM
}

// writeCatalog writes fixtureDoc at version v to path.
func writeCatalog(t *testing.T, path string, v int) {
	t.Helper()
	b, err := json.Marshal(fixtureDoc(v))
	if err != nil {
		t.Fatalf("marshal catalog: %v", err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatalf("write catalog: %v", err)
	}
}

// TestOpenSignsTheDocument pins the boot half of the acceptance: a
// signed, versioned catalog loads at boot, and what Open holds
// verifies against the guild's public key.
func TestOpenSignsTheDocument(t *testing.T) {
	s, _, pubPEM := openFixture(t, 7)
	v, cat, sig := s.Snapshot()
	if v != 7 {
		t.Fatalf("version = %d, want 7", v)
	}
	if len(cat.Models) != 1 || cat.Models[0].ID != "mock-8b-q4" {
		t.Fatalf("snapshot models = %+v", cat.Models)
	}
	pub := parsePub(t, pubPEM)
	if err := catalog.Verify(
		catalog.Signed{Version: v, Catalog: cat, Signature: sig},
		pub,
	); err != nil {
		t.Fatalf("the snapshot does not verify: %v", err)
	}
}

// TestSnapshotIsACopy pins isolation: a caller mutating the body a
// Snapshot handed it cannot corrupt the next Snapshot.
func TestSnapshotIsACopy(t *testing.T) {
	s, _, _ := openFixture(t, 1)
	_, cat, _ := s.Snapshot()
	cat.Models[0].Price.OutPer1k = 999
	cat.Models[0].Files[0].SHA256 = "tampered"
	_, cat2, _ := s.Snapshot()
	if cat2.Models[0].Price.OutPer1k != 2 ||
		cat2.Models[0].Files[0].SHA256 == "tampered" {
		t.Fatalf(
			"a Snapshot caller's writes reached the published catalog: %+v",
			cat2.Models[0],
		)
	}
}

// TestPricingAnswersTheSeam pins the relay's read: the model's
// manifest price and its tier's ceiling, an unlisted model's
// not-found.
func TestPricingAnswersTheSeam(t *testing.T) {
	s, _, _ := openFixture(t, 1)
	p, ceiling, ok := s.Pricing("mock-8b-q4")
	if !ok {
		t.Fatal("the catalog's own model is not found")
	}
	if p.InPer1k != 1 || p.OutPer1k != 2 {
		t.Fatalf("price = %+v, want the manifest's halves", p)
	}
	tier, ok := catalog.TierOf("t3")
	if !ok || ceiling != tier.TokSMax {
		t.Fatalf(
			"ceiling = %v, want tier t3's TokSMax %v",
			ceiling,
			tier.TokSMax,
		)
	}
	if _, _, ok := s.Pricing("not-in-catalog"); ok {
		t.Fatal("an unlisted model answered the pricing seam")
	}
}

// TestFloorAnswersTheSeam pins the admission gate's read (#62): the
// model's tier floor is its class's TokSMin, and an unlisted model
// names no floor — the gate judges nothing.
func TestFloorAnswersTheSeam(t *testing.T) {
	s, _, _ := openFixture(t, 1)
	floor, ok := s.Floor("mock-8b-q4")
	if !ok {
		t.Fatal("the catalog's own model is not found")
	}
	tier, ok := catalog.TierOf("t3")
	if !ok || floor != tier.TokSMin {
		t.Fatalf("floor = %v, want tier t3's TokSMin %v", floor, tier.TokSMin)
	}
	if _, ok := s.Floor("not-in-catalog"); ok {
		t.Fatal("an unlisted model answered the floor seam")
	}
}

// TestAssuranceMinAnswersTheSeam pins the router's read (#118): the
// entry's minimum rung where the founder set one, not-found where
// the entry requires nothing or the model is unlisted.
func TestAssuranceMinAnswersTheSeam(t *testing.T) {
	s, path, _ := openFixture(t, 1)
	if rung, ok := s.AssuranceMin("mock-8b-q4"); ok || rung != "" {
		t.Fatalf(
			"an entry with no minimum answered the seam: (%q, %v)",
			rung,
			ok,
		)
	}
	if _, ok := s.AssuranceMin("not-in-catalog"); ok {
		t.Fatal("an unlisted model answered the assurance-min seam")
	}

	d := fixtureDoc(2)
	d.Models[0].AssuranceMin = protocol.AssuranceHashVerified
	writeDoc(t, path, d)
	if _, err := s.Reload(); err != nil {
		t.Fatalf("reload: %v", err)
	}
	rung, ok := s.AssuranceMin("mock-8b-q4")
	if !ok || rung != protocol.AssuranceHashVerified {
		t.Fatalf(
			"rung = (%q, %v), want (hash-verified, true)",
			rung,
			ok,
		)
	}
}

// TestReloadPublishesTheChange pins the wire's other half: the
// founder edits the file with a version bump, Reload swaps the
// signed snapshot, and the OnChange callbacks fire.
func TestReloadPublishesTheChange(t *testing.T) {
	s, path, pubPEM := openFixture(t, 1)
	fired := make(chan int, 4)
	s.OnChange(func() {
		v, _, _ := s.Snapshot()
		fired <- v
	})

	// An unchanged reload publishes nothing.
	if published, err := s.Reload(); published || err != nil {
		t.Fatalf(
			"unchanged reload: published=%v err=%v, want false nil",
			published,
			err,
		)
	}

	writeCatalog(t, path, 2)
	published, err := s.Reload()
	if err != nil || !published {
		t.Fatalf("changed reload: published=%v err=%v", published, err)
	}
	v, cat, sig := s.Snapshot()
	if v != 2 {
		t.Fatalf("version = %d, want 2 — the bump is the change", v)
	}
	if err := catalog.Verify(
		catalog.Signed{Version: v, Catalog: cat, Signature: sig},
		parsePub(t, pubPEM),
	); err != nil {
		t.Fatalf("the reloaded snapshot does not verify: %v", err)
	}
	select {
	case got := <-fired:
		if got != 2 {
			t.Fatalf("OnChange saw version %d, want 2", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("OnChange never fired after a published reload")
	}
}

// TestReloadVersionDiscipline pins the curation rules: a same
// version with different content is refused (nodes compare
// catalog_version — a silent content change at the same number
// would strand them), a regression is refused, and a failed reload
// always keeps the last good snapshot.
func TestReloadVersionDiscipline(t *testing.T) {
	s, path, _ := openFixture(t, 2)

	// Same version, changed content.
	d := fixtureDoc(2)
	d.Models[0].Price.OutPer1k = 9
	writeDoc(t, path, d)
	if published, err := s.Reload(); err == nil || published {
		t.Fatalf(
			"same-version change: published=%v err=%v, want refused",
			published,
			err,
		)
	}
	if v, _, _ := s.Snapshot(); v != 2 {
		t.Fatalf("a refused reload moved the version to %d", v)
	}

	// A regression: version 1 after 2 was published.
	writeCatalog(t, path, 1)
	if published, err := s.Reload(); err == nil || published {
		t.Fatalf(
			"regression: published=%v err=%v, want refused",
			published,
			err,
		)
	}

	// A broken file keeps the snapshot.
	if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
		t.Fatalf("write broken file: %v", err)
	}
	if _, err := s.Reload(); err == nil {
		t.Fatal("a broken file reloaded")
	}
	v, cat, _ := s.Snapshot()
	if v != 2 || cat.Models[0].Price.OutPer1k != 2 {
		t.Fatalf(
			"a failed reload dropped the last good snapshot: v=%d price=%d",
			v,
			cat.Models[0].Price.OutPer1k,
		)
	}
}

// TestRunWatchesTheFile pins the watch: with a short interval, an
// edit with a version bump reaches Snapshot on its own — the
// founder never restarts the guildhall.
func TestRunWatchesTheFile(t *testing.T) {
	s, path, _ := openFixture(t, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.OnChange(func() { cancel() })
	go s.Run(ctx)

	// The write happens after Run is polling; a same-instant mtime
	// is fine — Reload reads the file, not the stat alone. The URL
	// grows too, so the size half of the stat check moves even on a
	// filesystem with coarse mtime granularity.
	time.Sleep(10 * time.Millisecond)
	d := fixtureDoc(2)
	d.Models[0].Files[0].URL += "-v2"
	writeDoc(t, path, d)

	select {
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("the watch never noticed the edit")
	}
	if v, _, _ := s.Snapshot(); v != 2 {
		t.Fatalf("version = %d, want 2 after the watch fired", v)
	}
}

// TestOpenRefusesBadConfig pins the flag pair's discipline: no
// path, no key, a missing key file, a missing catalog file, and an
// invalid catalog all fail at boot.
func TestOpenRefusesBadConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "catalog.json")
	keyPath := filepath.Join(dir, "key.pem")
	writeCatalog(t, path, 1)
	if _, err := catalog.GenerateKey(keyPath); err != nil {
		t.Fatalf("generate key: %v", err)
	}

	if _, err := catalog.Open(
		catalog.Config{Path: "", KeyPath: keyPath},
	); err == nil {
		t.Fatal("a service opened without a catalog file")
	}
	if _, err := catalog.Open(
		catalog.Config{Path: path, KeyPath: ""},
	); err == nil {
		t.Fatal("a service opened without a key file")
	}
	if _, err := catalog.Open(
		catalog.Config{Path: path, KeyPath: filepath.Join(dir, "no.pem")},
	); err == nil {
		t.Fatal("a service opened with a missing key")
	}
	if _, err := catalog.Open(
		catalog.Config{Path: filepath.Join(dir, "no.json"), KeyPath: keyPath},
	); err == nil {
		t.Fatal("a service opened with a missing catalog")
	}
	if err := os.WriteFile(
		filepath.Join(dir, "bad.json"),
		[]byte(`{"version":0}`),
		0o600,
	); err != nil {
		t.Fatalf("write bad catalog: %v", err)
	}
	if _, err := catalog.Open(
		catalog.Config{Path: filepath.Join(dir, "bad.json"), KeyPath: keyPath},
	); err == nil {
		t.Fatal("a service opened over an invalid catalog")
	}
}

// writeDoc writes an arbitrary document to path.
func writeDoc(t *testing.T, path string, d catalog.Document) {
	t.Helper()
	b, err := json.Marshal(d)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
}

// parsePub decodes a public key PEM.
func parsePub(t *testing.T, pemBytes []byte) ed25519.PublicKey {
	t.Helper()
	blk, _ := pem.Decode(pemBytes)
	if blk == nil {
		t.Fatalf("public half is not PEM: %q", pemBytes)
	}
	pub, err := x509.ParsePKIXPublicKey(blk.Bytes)
	if err != nil {
		t.Fatalf("parse public key: %v", err)
	}
	ed, ok := pub.(ed25519.PublicKey)
	if !ok {
		t.Fatalf("public key is %T, want ed25519", pub)
	}
	return ed
}

// TestManifestDigestAndAdvertised pin the attestation gate's seam
// (#44): the digest recomputed from the signed entry's files is the
// documented canonical domain, and Advertised answers it live —
// the model's digest matches, a foreign digest does not, an
// unlisted model does not, and a file-less entry attests nothing.
func TestManifestDigestAndAdvertised(t *testing.T) {
	s, _, _ := openFixture(t, 1)

	// The formula, restated where it is pinned: one line per file —
	// name, NUL, hash, NUL, size, newline — sha256'd, "sha256:"
	// prefixed. The URL is absent: the artifact's identity is its
	// bytes, not its transport.
	d, ok := catalog.ManifestDigest(
		&protocol.ModelEntry{Files: []protocol.ModelFile{{
			Name: "mock-8b-q4.gguf", SHA256: strings.Repeat("9f2c", 16), Bytes: 1048576,
		}}},
	)
	if !ok {
		t.Fatal("a filed entry has no digest")
	}
	h := sha256.Sum256(
		[]byte(
			"mock-8b-q4.gguf\x00" + strings.Repeat(
				"9f2c",
				16,
			) + "\x001048576\n",
		),
	)
	if want := "sha256:" + hex.EncodeToString(h[:]); d != want {
		t.Fatalf("digest = %q, want %q", d, want)
	}
	if _, ok := catalog.ManifestDigest(&protocol.ModelEntry{}); ok {
		t.Fatal("a file-less entry has a digest")
	}

	// The service answers the gate from the signed entry.
	if !s.Advertised("mock-8b-q4", d) {
		t.Fatal("the manifest's own digest does not attest")
	}
	if !s.Advertised("mock-8b-q4", strings.ToUpper(d)) {
		t.Fatal("digest case is significant — the wire is case-insensitive hex")
	}
	if s.Advertised("mock-8b-q4", "sha256:"+strings.Repeat("0", 64)) {
		t.Fatal("a foreign digest attested")
	}
	if s.Advertised("not-in-catalog", d) {
		t.Fatal("an unlisted model attested")
	}
	if s.Advertised("", "") {
		t.Fatal("an empty model attested")
	}
}

// TestAdvertisedAcrossArtifacts pins the attestation gate's reach
// across the attached containers (#89): an entry's top-level files
// digest and every artifact set's digest attest — the same canonical
// domain whatever container the bytes ride in — and a digest from a
// container the guild did not sign does not.
func TestAdvertisedAcrossArtifacts(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "catalog.json")
	keyPath := filepath.Join(dir, "key.pem")
	doc := fixtureDoc(1)
	doc.Models[0].Artifacts = []protocol.ArtifactSet{
		{Format: "safetensors", Files: []protocol.ModelFile{
			{
				Name:   "model.safetensors.index.json",
				SHA256: strings.Repeat("11", 32),
				Bytes:  1024,
			},
			{
				Name:   "model-00001-of-00002.safetensors",
				SHA256: strings.Repeat("22", 32),
				Bytes:  4 << 30,
			},
		}},
		{Format: "rad", Files: []protocol.ModelFile{
			{
				Name:   "mock-8b-q4.rad",
				SHA256: strings.Repeat("44", 32),
				Bytes:  5 << 30,
			},
		}},
	}
	b, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("marshal catalog: %v", err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := catalog.GenerateKey(keyPath); err != nil {
		t.Fatal(err)
	}
	s, err := catalog.Open(catalog.Config{Path: path, KeyPath: keyPath})
	if err != nil {
		t.Fatalf("open: %v", err)
	}

	for _, c := range []struct {
		what  string
		files []protocol.ModelFile
	}{{"the guild-built files set", doc.Models[0].Files},
		{"the safetensors set", doc.Models[0].Artifacts[0].Files},
		{"the .rad container", doc.Models[0].Artifacts[1].Files}} {
		d, ok := catalog.FilesDigest(c.files)
		if !ok {
			t.Fatalf("%s: no digest", c.what)
		}
		if !s.Advertised("mock-8b-q4", d) {
			t.Errorf("the %s's digest does not attest", c.what)
		}
	}
	if s.Advertised("mock-8b-q4", "sha256:"+strings.Repeat("7", 64)) {
		t.Fatal("a digest from an unsigned container attested")
	}
}
