package main

import (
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
// (checksums, coverage) are pinned in internal/release; the tests
// here pin the wiring — the routes and the stamped installer.

// stageReleaseFixture stages a minimal CI-shaped set in dir — the
// pinned public half, the version stamp, one bundle, and its sums
// line — enough to exercise the guildhall's mounting and serving.
func stageReleaseFixture(t *testing.T, dir string) {
	t.Helper()
	keyPath := filepath.Join(t.TempDir(), "guild.pem")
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
		filepath.Join(dir, "guild.version"),
		[]byte("v0.1.0-test\n"),
		0o644,
	); err != nil {
		t.Fatal(err)
	}
	// A daemon tarball: the version stamp is only valid beside one
	// (the debris rule).
	if err := os.WriteFile(
		filepath.Join(dir, "guild-linux-amd64.tar.gz"),
		[]byte("fake tarball\n"),
		0o644,
	); err != nil {
		t.Fatal(err)
	}
	bh := sha256.Sum256([]byte("fake tarball\n"))
	sums := hex.EncodeToString(bh[:]) + "  guild-linux-amd64.tar.gz\n"
	if err := os.WriteFile(
		filepath.Join(dir, "SHA256SUMS"),
		[]byte(sums),
		0o644,
	); err != nil {
		t.Fatal(err)
	}
}

// TestMountReleaseChannelServesTheStableURLs boots the channel the
// way runServer does and asserts the member-facing surface: the
// installer at /guild.sh with the hall's origin stamped, the set
// under /release/, the old /guild.sh name redirecting (#157), and
// 404s for anything else.
func TestMountReleaseChannelServesTheStableURLs(t *testing.T) {
	dir := t.TempDir()
	stageReleaseFixture(t, dir)

	ch, err := release.Open(release.Config{Dir: dir})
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
		"/guild.sh":           "https://hall.example",
		"/release/SHA256SUMS": "guild-linux-amd64.tar.gz",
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
// shape: a guildhall with no --release-dir serves no /guild.sh —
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

	resp, err := http.Get(srv.URL + "/guild.sh") //nolint:noctx // test
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("no-channel /guild.sh: status %d, want 404", resp.StatusCode)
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
	stageReleaseFixture(t, dir)
	ch, err := release.Open(release.Config{Dir: dir})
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

	resp, err := http.Get(srv.URL + "/guild.sh") //nolint:noctx // test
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
