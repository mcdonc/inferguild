package main

import (
	"bytes"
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

// captureStderr runs fn with os.Stderr pointed at a pipe and
// returns what fn wrote there. openTrustRoot's boot note rides
// stderr.
func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	old := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = w
	done := make(chan string, 1)
	go func() {
		b, _ := io.ReadAll(r)
		done <- string(b)
	}()
	fn()
	_ = w.Close()
	os.Stderr = old
	s := <-done
	_ = r.Close()
	return s
}

func TestOpenTrustRoot(t *testing.T) {
	// No catalog key: no derived trust root, no error.
	got, err := openTrustRoot(serverCfg{})
	if err != nil || got != nil {
		t.Fatalf("no key: %v, %v", got, err)
	}

	dir := t.TempDir()
	missing := filepath.Join(dir, "nope.pem")
	if _, err := openTrustRoot(
		serverCfg{catalogKeyPath: missing},
	); err == nil {
		t.Fatal("missing key file: want error")
	}

	bad := filepath.Join(dir, "bad.pem")
	if err := os.WriteFile(bad, []byte("not a pem"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := openTrustRoot(
		serverCfg{catalogKeyPath: bad},
	); err == nil {
		t.Fatal("non-PEM key file: want error")
	}

	// A real key derives the PEM keygen prints, and says so at
	// boot.
	keyPath := filepath.Join(dir, "key.pem")
	pubPEM, err := catalog.GenerateKey(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	var derived []byte
	note := captureStderr(t, func() {
		derived, err = openTrustRoot(serverCfg{catalogKeyPath: keyPath})
	})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(derived, pubPEM) {
		t.Fatalf(
			"derived half differs from the half keygen printed:\n%s\n%s",
			derived, pubPEM,
		)
	}
	if !strings.Contains(note, keyPath) ||
		!strings.Contains(note, "/release/"+trustRootFile) {
		t.Fatalf("boot note lacks the derivation: %q", note)
	}
}

func TestMountTrustRootServesTheDerivedPEM(t *testing.T) {
	pemBody := []byte(
		"-----BEGIN PUBLIC KEY-----\nZmFrZQ==\n-----END PUBLIC KEY-----\n",
	)
	mux := http.NewServeMux()
	mountTrustRoot(mux, pemBody)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	resp, err := http.Get(srv.URL + "/release/" + trustRootFile)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("status %d, want 200", resp.StatusCode)
	}
	if !bytes.Equal(body, pemBody) {
		t.Errorf("body %q, want %q", body, pemBody)
	}
	ct := resp.Header.Get("Content-Type")
	if ct != "text/plain; charset=utf-8" {
		t.Errorf("content-type %q", ct)
	}
	if n := resp.Header.Get("X-Content-Type-Options"); n != "nosniff" {
		t.Errorf("X-Content-Type-Options %q", n)
	}

	// HEAD answers with the same shape and no body.
	req, err := http.NewRequest(
		http.MethodHead, srv.URL+"/release/"+trustRootFile, nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || len(body) != 0 {
		t.Errorf("HEAD: status %d, body %q", resp.StatusCode, body)
	}

	// Any other method is refused with Allow.
	resp, err = http.Post(srv.URL+"/release/"+trustRootFile, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST: status %d, want 405", resp.StatusCode)
	}
	if allow := resp.Header.Get("Allow"); allow != "GET, HEAD" {
		t.Errorf("Allow %q, want %q", allow, "GET, HEAD")
	}
}

func TestMountTrustRootNilRegistersNothing(t *testing.T) {
	mux := http.NewServeMux()
	mountTrustRoot(mux, nil)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	resp, err := http.Get(srv.URL + "/release/" + trustRootFile)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("no trust root: status %d, want 404", resp.StatusCode)
	}
}

func TestTrustRootBeatsTheStagedChannelForItsName(t *testing.T) {
	// A staged set carries its own .pub. The derived route is an
	// exact match and wins, so the half members pin is the half
	// that signs even when a staged copy disagrees.
	dir := t.TempDir()
	stageReleaseFixture(t, dir)
	ch, err := release.Open(release.Config{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	otherPEM, err := catalog.GenerateKey(
		filepath.Join(t.TempDir(), "other.pem"),
	)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mountReleaseChannel(mux, ch)
	mountTrustRoot(mux, otherPEM)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	resp, err := http.Get(srv.URL + "/release/" + trustRootFile)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !bytes.Equal(body, otherPEM) {
		t.Error("served .pub is the staged copy, not the derived half")
	}

	// The rest of the set still serves from the channel.
	resp, err = http.Get(srv.URL + "/release/SHA256SUMS")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("SHA256SUMS: status %d, want 200", resp.StatusCode)
	}
}
