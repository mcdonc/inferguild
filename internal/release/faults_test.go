package release

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mcdonc/inferguild/internal/catalog"
)

// dirFileNames' faults: a dir that cannot be read, and a dir that
// holds a subdirectory.
func TestDirFileNamesFaults(t *testing.T) {
	if _, err := dirFileNames("/nonexistent-release-dir"); err == nil ||
		!strings.Contains(err.Error(), "open dir") {
		t.Errorf("nonexistent: %v", err)
	}
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := dirFileNames(dir); err == nil ||
		!strings.Contains(err.Error(), "subdirectories") {
		t.Errorf("subdir: %v", err)
	}
}

// readSums' faults: a missing file, an empty line, and a line that
// is not sha256sum text format.
func TestReadSumsFaults(t *testing.T) {
	dir := t.TempDir()
	if _, err := readSums(dir); err == nil ||
		!strings.Contains(err.Error(), "no SHA256SUMS") {
		t.Errorf("missing: %v", err)
	}
	sumsPath := filepath.Join(dir, "SHA256SUMS")
	if err := os.WriteFile(sumsPath, []byte("\n\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := readSums(dir); err == nil ||
		!strings.Contains(err.Error(), "empty line") {
		t.Errorf("empty line: %v", err)
	}
	if err := os.WriteFile(
		sumsPath, []byte("not-a-hash  guild-linux-amd64.tar.gz\n"), 0600,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := readSums(dir); err == nil ||
		!strings.Contains(err.Error(), "not sha256sum text format") {
		t.Errorf("bad line: %v", err)
	}
	// A 64-character word that is not hex: the length check passes,
	// the character check refuses.
	if err := os.WriteFile(
		sumsPath,
		[]byte(strings.Repeat("z", 64)+"  guild-linux-amd64.tar.gz\n"),
		0600,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := readSums(dir); err == nil ||
		!strings.Contains(err.Error(), "not sha256sum text format") {
		t.Errorf("non-hex digest: %v", err)
	}
}

// buildManifest's faults: a set with no guild bundles, and a version
// file that is not one short line.
func TestBuildManifestFaults(t *testing.T) {
	dir := t.TempDir()
	if _, err := buildManifest(dir, map[string]string{
		"something-else.tar.gz": "abc",
	}); err == nil || !strings.Contains(err.Error(), "no guild-") {
		t.Errorf("no bundles: %v", err)
	}
	versionPath := filepath.Join(dir, "guild.version")
	if err := os.WriteFile(versionPath, []byte("  \n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := buildManifest(dir, map[string]string{
		"guild-linux-amd64.tar.gz": "abc",
	}); err == nil ||
		!strings.Contains(err.Error(), "not one short version line") {
		t.Errorf("bad version: %v", err)
	}
}

// readGuildVersion's faults: a missing file and a spaced line.
func TestReadGuildVersionFaults(t *testing.T) {
	dir := t.TempDir()
	if _, err := readGuildVersion(dir); err == nil ||
		!strings.Contains(err.Error(), "no guild.version") {
		t.Errorf("missing: %v", err)
	}
	if err := os.WriteFile(
		filepath.Join(dir, "guild.version"), []byte("v1 two\n"), 0600,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := readGuildVersion(dir); err == nil ||
		!strings.Contains(err.Error(), "not one short version line") {
		t.Errorf("spaced: %v", err)
	}
}

// fileSha256's faults: a file that cannot be opened, and one that
// opens but cannot be read.
func TestFileSha256Faults(t *testing.T) {
	if _, err := fileSha256("/nonexistent-release-file"); err == nil {
		t.Error("missing file hashed")
	}
	// A directory opens, and the copy off it fails.
	if _, err := fileSha256(t.TempDir()); err == nil {
		t.Error("directory hashed")
	}
}

// TestOpenFaultArms: Open's remaining error arms — the missing sums
// file, the missing signing key, and a set with no guild bundles.
func TestOpenFaultArms(t *testing.T) {
	if _, err := Open(Config{Dir: "/nonexistent-release-dir"}); err == nil ||
		!strings.Contains(err.Error(), "open dir") {
		t.Errorf("nonexistent: %v", err)
	}

	// The sums file removed: readSums fails.
	f := stageSet(t, nil)
	if err := os.Remove(filepath.Join(f.dir, "SHA256SUMS")); err != nil {
		t.Fatal(err)
	}
	if _, err := openWith(t, f); err == nil ||
		!strings.Contains(err.Error(), "no SHA256SUMS") {
		t.Errorf("no sums: %v", err)
	}

	// The signing key removed: the whitelist's stat fails. The key
	// is not a sums target, so coverage and hashing pass first.
	f = stageSet(t, nil)
	if err := os.Remove(
		filepath.Join(f.dir, "guild-engine-signing.pub"),
	); err != nil {
		t.Fatal(err)
	}
	if _, err := openWith(t, f); err == nil ||
		!strings.Contains(err.Error(), "guild-engine-signing.pub") {
		t.Errorf("no key: %v", err)
	}

	// No guild bundles: the manifest refuses the set.
	f = stageSet(t, func(files map[string][]byte) {
		files["bundle-amd64.tar.gz"] = files["guild-linux-amd64.tar.gz"]
		delete(files, "guild-linux-amd64.tar.gz")
		files["bundle-arm64.tar.gz"] = files["guild-linux-arm64.tar.gz"]
		delete(files, "guild-linux-arm64.tar.gz")
	})
	if _, err := openWith(t, f); err == nil ||
		!strings.Contains(err.Error(), "no guild-") {
		t.Errorf("no bundles: %v", err)
	}

	// An artifact that exists but cannot be opened: hashing fails.
	// The permission fault needs a uid that chmod binds.
	if os.Geteuid() == 0 {
		t.Skip("the permission fault needs a non-root uid")
	}
	f = stageSet(t, nil)
	art := filepath.Join(f.dir, "guild-linux-amd64.tar.gz")
	if err := os.Chmod(art, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := openWith(t, f); err == nil ||
		!strings.Contains(err.Error(), "guild-linux-amd64") {
		t.Errorf("unreadable artifact: %v", err)
	}
	_ = os.Chmod(art, 0644)
}

// stagePartialSet stages a release dir whose sums pin only the
// artifact: guild.version is absent and unpinned, so the metadata
// loop's own stat decides it.
func stagePartialSet(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{dir: t.TempDir()}
	body := []byte("not really a tarball")
	if err := os.WriteFile(
		filepath.Join(f.dir, "guild-linux-amd64.tar.gz"), body, 0644,
	); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(body)
	sums := hex.EncodeToString(sum[:]) + "  guild-linux-amd64.tar.gz\n"
	if err := os.WriteFile(
		filepath.Join(f.dir, "SHA256SUMS"), []byte(sums), 0644,
	); err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(t.TempDir(), "key.pem")
	pub, err := catalog.GenerateKey(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(
		filepath.Join(f.dir, "guild-engine-signing.pub"), pub, 0644,
	); err != nil {
		t.Fatal(err)
	}
	return f
}

// TestIndexArtifactsMetadataArms: the metadata loop's two stat
// outcomes for an unpinned, absent guild.version — the missing file
// skips, and a stat that fails for any other reason refuses.
func TestIndexArtifactsMetadataArms(t *testing.T) {
	// Absent and unpinned: the loop skips it, and the manifest's
	// own version read is what refuses the set.
	f := stagePartialSet(t)
	if _, err := openWith(t, f); err == nil ||
		!strings.Contains(err.Error(), "guild.version") {
		t.Errorf("absent version: %v", err)
	}

	// A self-referential symlink: the stat fails with ELOOP, which
	// is not "not exist", so the loop refuses.
	f = stagePartialSet(t)
	if err := os.Symlink(
		"guild.version", filepath.Join(f.dir, "guild.version"),
	); err != nil {
		t.Fatal(err)
	}
	if _, err := openWith(t, f); err == nil ||
		!strings.Contains(err.Error(), "guild.version") {
		t.Errorf("loop version: %v", err)
	}
}

// TestParseGuildNamesFaults: a guild name without the os-arch split
// is not a bundle, and the parse skips it.
func TestParseGuildNamesFaults(t *testing.T) {
	refs := parseGuildNames(map[string]string{
		"guild-bad.tar.gz": "abc",
	})
	if len(refs) != 0 {
		t.Errorf("refs = %v", refs)
	}
}

// TestHandlerUnreadableArtifact: the whitelist serves a file the
// disk no longer holds — the handler answers 503, not a crash.
func TestHandlerUnreadableArtifact(t *testing.T) {
	f := stageSet(t, nil)
	ch, err := openWith(t, f)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(
		filepath.Join(f.dir, "guild-linux-amd64.tar.gz"),
	); err != nil {
		t.Fatal(err)
	}
	srv := serve(t, ch)
	sc, _ := get(t, srv, "/release/guild-linux-amd64.tar.gz")
	if sc != http.StatusServiceUnavailable {
		t.Errorf("status = %d", sc)
	}
}

// TestRecipeHandlerRefusesPost: the recipe is a read; a POST gets
// the method refusal.
func TestRecipeHandlerRefusesPost(t *testing.T) {
	f := stageSet(t, nil)
	ch, err := openWith(t, f)
	if err != nil {
		t.Fatal(err)
	}
	srv := serve(t, ch)
	req, err := http.NewRequest("POST", srv.URL+"/guild-recipe", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("status = %d", resp.StatusCode)
	}
}
