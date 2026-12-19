package main

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/mcdonc/inferguild/internal/catalog"
	"github.com/mcdonc/inferguild/internal/release"
)

// The guildhall side of #54: the release channel mounts on the
// guildhall's mux at the stable URLs and serves exactly what the
// release package verified. The channel's own verification rules
// (signature, hashes, coverage) are pinned in internal/release; the
// tests here pin the wiring — the routes, the stamped installer, and
// the -release-dir / -catalog-key pairing gate.

// stageReleaseFixture stages a minimal CI-shaped set in dir, signed
// by the key at keyPath (minted with the production keygen — the
// same file shape an operator passes -catalog-key). It stages the
// trust trio plus one bundle, enough to exercise the guildhall's
// mounting and serving.
func stageReleaseFixture(t *testing.T, dir, keyPath string) {
	t.Helper()
	pubPEM, err := catalog.GenerateKey(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(
		filepath.Join(dir, "guild-engine-signing.pub"),
		pubPEM,
		0o644,
	); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(
		filepath.Join(dir, "beadle.version"),
		[]byte("v0.1.0-test\n"),
		0o644,
	); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(
		filepath.Join(dir, "version.json"),
		[]byte(`{"schema":1,"llama_cpp":{"tag":"v1.2.0",`+
			`"commit":"7b923e60af99239b876f33c192b736623ab573cf",`+
			`"build":13368},"backends":{}}`),
		0o644,
	); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(dir, "llama-engine-cpu-b13368.tar.gz")
	if err := os.WriteFile(
		archive,
		[]byte("fake gzip bytes\n"),
		0o644,
	); err != nil {
		t.Fatal(err)
	}
	// A beadle tarball too: the version stamp is only valid beside
	// one (the debris rule).
	if err := os.WriteFile(
		filepath.Join(dir, "beadle-linux-amd64.tar.gz"),
		[]byte("fake tarball\n"),
		0o644,
	); err != nil {
		t.Fatal(err)
	}
	sum, err := os.ReadFile(archive)
	if err != nil {
		t.Fatal(err)
	}
	h := sha256.Sum256(sum)
	bh := sha256.Sum256([]byte("fake tarball\n"))
	sums := hex.EncodeToString(h[:]) + "  llama-engine-cpu-b13368.tar.gz\n" +
		hex.EncodeToString(bh[:]) + "  beadle-linux-amd64.tar.gz\n"
	priv, err := catalog.LoadPrivateKey(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	sig := ed25519.Sign(priv, []byte(sums))
	if err := os.WriteFile(
		filepath.Join(dir, "SHA256SUMS"),
		[]byte(sums),
		0o644,
	); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(
		filepath.Join(dir, "SHA256SUMS.sig"),
		sig,
		0o644,
	); err != nil {
		t.Fatal(err)
	}
}

// TestMountReleaseChannelServesTheStableURLs boots the channel the
// way runServer does and asserts the member-facing surface: the
// installer at /beadle.sh with the hall's origin stamped, the set
// under /release/, and 404s for anything else.
func TestMountReleaseChannelServesTheStableURLs(t *testing.T) {
	dir := t.TempDir()
	keyPath := filepath.Join(t.TempDir(), "guild.pem")
	stageReleaseFixture(t, dir, keyPath)

	ch, err := release.Open(release.Config{Dir: dir, KeyPath: keyPath})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	mux := http.NewServeMux()
	mountReleaseChannel(
		mux,
		ch,
		"https://hall.example",
		slog.New(slog.NewTextHandler(io.Discard, nil)),
	)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	for path, want := range map[string]string{
		"/beadle.sh":          "https://hall.example",
		"/release/SHA256SUMS": "llama-engine-cpu-b13368.tar.gz",
	} {
		resp, err := http.Get(srv.URL + path) //nolint:noctx // test
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("%s: status %d, want 200", path, resp.StatusCode)
		}
		if !strings.Contains(string(body), want) {
			t.Errorf("%s: body lacks %q", path, want)
		}
	}
	resp, err := http.Get(
		srv.URL + "/release/secret.pem",
	) //nolint:noctx // test
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("unlisted path: status %d, want 404", resp.StatusCode)
	}
}

// TestMountReleaseChannelWithoutDirRegistersNothing pins the off
// shape: a guildhall with no -release-dir serves no /beadle.sh —
// the dev loop's valid posture.
func TestMountReleaseChannelWithoutDirRegistersNothing(t *testing.T) {
	mux := http.NewServeMux()
	mountReleaseChannel(
		mux,
		nil,
		"https://hall.example",
		slog.New(slog.NewTextHandler(io.Discard, nil)),
	)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	resp, err := http.Get(srv.URL + "/beadle.sh") //nolint:noctx // test
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("no-channel /beadle.sh: status %d, want 404", resp.StatusCode)
	}
}

// TestOpenReleaseRequiresTheGuildKey pins the pairing gate's reason:
// a set signed by one key and opened with another refuses — the
// guildhall will not serve a release it cannot tie to its own trust
// root (the same key the catalog uses).
func TestOpenReleaseRequiresTheGuildKey(t *testing.T) {
	dir := t.TempDir()
	keyPath := filepath.Join(t.TempDir(), "guild.pem")
	stageReleaseFixture(t, dir, keyPath)

	if _, err := release.Open(
		release.Config{Dir: dir, KeyPath: keyPath},
	); err != nil {
		t.Fatalf("own key: %v", err)
	}
	other := filepath.Join(t.TempDir(), "other.pem")
	if _, err := catalog.GenerateKey(other); err != nil {
		t.Fatal(err)
	}
	_, err := release.Open(release.Config{Dir: dir, KeyPath: other})
	if err == nil || !strings.Contains(err.Error(), "does not verify") {
		t.Errorf("foreign key: err = %v, want a signature refusal", err)
	}
}

// sortNames keeps the fixture writer honest if it grows.
var _ = sort.Strings

// TestMountReleaseChannelRefusesUnstampableOrigin pins the stamp
// guard: a base with shell metacharacters is never injected into the
// served script — the installer keeps its placeholder and demands an
// explicit URL instead.
func TestMountReleaseChannelRefusesUnstampableOrigin(t *testing.T) {
	dir := t.TempDir()
	keyPath := filepath.Join(t.TempDir(), "guild.pem")
	stageReleaseFixture(t, dir, keyPath)
	ch, err := release.Open(release.Config{Dir: dir, KeyPath: keyPath})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mountReleaseChannel(
		mux,
		ch,
		"https://hall.example/$(reboot)",
		slog.New(slog.NewTextHandler(io.Discard, nil)),
	)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	resp, err := http.Get(srv.URL + "/beadle.sh") //nolint:noctx // test
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d, want 200 (unstamped fallback)", resp.StatusCode)
	}
	if strings.Contains(string(body), "$(reboot)") {
		t.Error("the injected base reached the served script")
	}
	if !strings.Contains(string(body), release.OriginPlaceholder) {
		t.Error(
			"the script kept no placeholder — it cannot demand an explicit URL",
		)
	}
}
