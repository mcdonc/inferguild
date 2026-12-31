package catalog_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/catalog"
	"github.com/mcdonc/inferguild/protocol"
)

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

// TestOpenStripsRetiredBlocks pins the hall's boot on an old-shape
// state file (#563): Open serves, the published body carries no
// manifest and still verifies, and the warning names the strip.
// The file on disk keeps its dead bytes until the next write —
// the bless merge re-marshals the stripped view, and the file
// heals itself.
func TestOpenStripsRetiredBlocks(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "catalog.json")
	keyPath := filepath.Join(dir, "key.pem")
	d := fixtureDoc(5)
	d.Models[0].Files = legacyFiles()
	d.Models[0].Artifacts = []protocol.ArtifactSet{{
		Format: "gguf", Files: legacyFiles(),
	}}
	writeDoc(t, path, d)
	pubPEM, err := catalog.GenerateKey(keyPath)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	var logBuf bytes.Buffer
	s, err := catalog.Open(catalog.Config{
		Path:          path,
		KeyPath:       keyPath,
		WatchInterval: 5 * time.Millisecond,
		Log:           slog.New(slog.NewTextHandler(&logBuf, nil)),
	})
	if err != nil {
		t.Fatalf("open refused the old-shape file: %v", err)
	}
	v, cat, sig := s.Snapshot()
	if v != 5 || len(cat.Models) != 1 {
		t.Fatalf("snapshot = %d %+v", v, cat.Models)
	}
	if len(cat.Models[0].Files) != 0 || len(cat.Models[0].Artifacts) != 0 {
		t.Fatalf(
			"the published body carries a manifest: %+v", cat.Models[0],
		)
	}
	pub := parsePub(t, pubPEM)
	if err := catalog.Verify(
		catalog.Signed{Version: v, Catalog: cat, Signature: sig}, pub,
	); err != nil {
		t.Fatalf("the stripped snapshot does not verify: %v", err)
	}
	line := logBuf.String()
	for _, want := range []string{
		"strip the files block", "strip the artifacts block",
	} {
		if !strings.Contains(line, want) {
			t.Fatalf("the strip was not logged (%q):\n%s", want, line)
		}
	}
}

// TestReloadStripsAtSameVersion pins the founder's hand-strip at
// the same version (#563): the file gains a dead block at the
// published version, Load strips it, the published bytes do not
// move, and Reload reports no publish. The watch path stays
// quiet for an edit that changes no published byte — the strip
// was never part of the signed body.
func TestReloadStripsAtSameVersion(t *testing.T) {
	s, path, _ := openFixture(t, 3)
	d := fixtureDoc(3)
	d.Models[0].Files = legacyFiles()
	writeDoc(t, path, d)
	changed, err := s.Reload()
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if changed {
		t.Fatal("a strip-only edit published a change")
	}
	v, cat, _ := s.Snapshot()
	if v != 3 || len(cat.Models[0].Files) != 0 {
		t.Fatalf("snapshot = %d %+v", v, cat.Models)
	}
}

// TestReloadRepublishsBumpedOldShapeFile pins the bumped edit
// (#563): the file still carries the blocks at a new version,
// Reload strips, and the republished body carries no manifest and
// verifies. The hall republishes the declared shape at the bumped
// version; the file keeps its dead bytes until the next write.
func TestReloadRepublishsBumpedOldShapeFile(t *testing.T) {
	s, path, pubPEM := openFixture(t, 3)
	d := fixtureDoc(4)
	d.Models[0].Files = legacyFiles()
	writeDoc(t, path, d)
	changed, err := s.Reload()
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if !changed {
		t.Fatal("a version bump did not publish")
	}
	v, cat, sig := s.Snapshot()
	if v != 4 {
		t.Fatalf("version = %d, want 4", v)
	}
	if len(cat.Models[0].Files) != 0 {
		t.Fatalf(
			"the republished body carries a manifest: %+v", cat.Models[0],
		)
	}
	pub := parsePub(t, pubPEM)
	if err := catalog.Verify(
		catalog.Signed{Version: v, Catalog: cat, Signature: sig}, pub,
	); err != nil {
		t.Fatalf("the republished catalog does not verify: %v", err)
	}
}

func TestSnapshotIsACopy(t *testing.T) {
	s, _, _ := openFixture(t, 1)
	_, cat, _ := s.Snapshot()
	cat.Models[0].Price.OutPer1k = 999
	_, cat2, _ := s.Snapshot()
	if cat2.Models[0].Price.OutPer1k != 2 {
		t.Fatalf(
			"a Snapshot caller's writes reached the published catalog: %+v",
			cat2.Models[0],
		)
	}
}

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

// TestPricingCeilingOverride pins #390: an entry's own ceiling
// answers the plausibility seam when positive, replacing the tier
// band. The band answers when the field is absent —
// TestPricingAnswersTheSeam pins that half. Both directions of
// the replacement are the same mechanism, so one override value
// pins it: the founder may raise the ceiling above the band or
// lower it to the floor's edge, and Validate holds the range
// (never below the floor, never negative).
func TestPricingCeilingOverride(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "catalog.json")
	d := fixtureDoc(1)
	d.Models[0].TokSCeiling = 250
	b, err := json.Marshal(d)
	if err != nil {
		t.Fatalf("marshal fixture: %v", err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatalf("write catalog: %v", err)
	}
	keyPath := filepath.Join(dir, "key.pem")
	if _, err := catalog.GenerateKey(keyPath); err != nil {
		t.Fatalf("generate key: %v", err)
	}
	s, err := catalog.Open(catalog.Config{
		Path:          path,
		KeyPath:       keyPath,
		WatchInterval: 5 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	_, ceiling, ok := s.Pricing("mock-8b-q4")
	if !ok {
		t.Fatal("the catalog's own model is not found")
	}
	if ceiling != 250 {
		t.Fatalf("ceiling = %v, want the entry's own 250", ceiling)
	}
}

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

func TestReloadPublishesTheChange(t *testing.T) {
	s, path, pubPEM := openFixture(t, 1)
	fired := make(chan int, 4)
	s.OnChange(func() {
		v, _, _ := s.Snapshot()
		fired <- v
	})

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

func TestRunWatchesTheFile(t *testing.T) {
	s, path, _ := openFixture(t, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.OnChange(func() { cancel() })
	go s.Run(ctx)

	// The write happens after Run is polling; a same-instant mtime
	// is fine — Reload reads the file, not the stat alone. The
	// context window grows too, so the size half of the stat check
	// moves even on a filesystem with coarse mtime granularity.
	time.Sleep(10 * time.Millisecond)
	d := fixtureDoc(2)
	d.Models[0].Context += 1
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
