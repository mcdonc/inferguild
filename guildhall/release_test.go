package main

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mcdonc/inferguild/internal/catalog"
	"github.com/mcdonc/inferguild/internal/invite"
	"github.com/mcdonc/inferguild/internal/release"
)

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

func TestMountReleaseChannelServesTheStableURLs(t *testing.T) {
	dir := t.TempDir()
	stageReleaseFixture(t, dir)

	ch, err := release.Open(release.Config{Dir: dir})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	mux := http.NewServeMux()
	mountReleaseChannel(mux, ch)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	for path, want := range map[string]string{
		"/release/SHA256SUMS": "guild-linux-amd64.tar.gz",
		// The index (#464) lists the served set through the
		// real mount.
		"/release/": "guild-linux-amd64.tar.gz",
	} {
		resp, err := http.Get(srv.URL + path)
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
	)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("unlisted path: status %d, want 404", resp.StatusCode)
	}

	// The bare /release redirects to the index directory, query
	// and all (#464).
	noFollow := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err = noFollow.Get(srv.URL + "/release?x=1")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMovedPermanently {
		t.Errorf("bare /release: status %d, want 301", resp.StatusCode)
	}
	if loc := resp.Header.Get("Location"); loc != "/release/?x=1" {
		t.Errorf("location %q, want /release/?x=1", loc)
	}

	// The recipe routes are permanent redirects to the docs page
	// (#596): the recipe left the hall, so no stamped copy is
	// served and no second copy can drift.
	for _, path := range []string{"/guild-recipe", "/beadle-recipe"} {
		resp, err = noFollow.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusMovedPermanently {
			t.Errorf("%s: status %d, want 301", path, resp.StatusCode)
		}
		if loc := resp.Header.Get("Location"); loc != invite.RecipeURL {
			t.Errorf("%s: location %q, want %q", path, loc,
				invite.RecipeURL)
		}
	}
}

func TestMountReleaseChannelWithoutDirRegistersNothing(t *testing.T) {
	mux := http.NewServeMux()
	mountReleaseChannel(mux, nil)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	resp, err := http.Get(srv.URL + "/release/SHA256SUMS")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("no-channel /release/SHA256SUMS: status %d, want 404",
			resp.StatusCode)
	}
	noFollow := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	// The recipe redirect carries no bytes of the set, so it
	// mounts with or without a channel (#596): an old invite
	// mail's pointer resolves on every hall. The client does not
	// follow: the target is the docs site, not a local page.
	resp, err = noFollow.Get(srv.URL + "/guild-recipe")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMovedPermanently {
		t.Errorf("no-channel /guild-recipe: status %d, want 301",
			resp.StatusCode)
	}
	if loc := resp.Header.Get("Location"); loc != invite.RecipeURL {
		t.Errorf("no-channel /guild-recipe: location %q, want %q", loc,
			invite.RecipeURL)
	}
}
