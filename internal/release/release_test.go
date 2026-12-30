package release

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mcdonc/inferguild/internal/catalog"
)

type fixture struct {
	dir string
}

type tarEntry struct {
	name string
	mode int64
	body string
}

func tarGz(t *testing.T, entries ...tarEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	for _, e := range entries {
		if err := tw.WriteHeader(
			&tar.Header{Name: e.name, Mode: e.mode, Size: int64(len(e.body))},
		); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(e.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func stageSet(t *testing.T, mutate func(files map[string][]byte)) *fixture {
	t.Helper()
	f := &fixture{dir: t.TempDir()}
	keyPath := filepath.Join(t.TempDir(), "guild.pem")
	pubPEM, err := catalog.GenerateKey(keyPath)
	if err != nil {
		t.Fatal(err)
	}

	files := map[string][]byte{
		"guild-linux-amd64.tar.gz": tarGz(
			t,
			tarEntry{
				name: "guild",
				mode: 0o755,
				body: "#!/bin/sh\n" +
					"case \"$1 $2\" in \"serve --version\") " +
					"echo \"guild v0.1.0-test\";; esac\n",
			},
		),
		"guild-linux-arm64.tar.gz": tarGz(
			t,
			tarEntry{
				name: "guild",
				mode: 0o755,
				body: "#!/bin/sh\n" +
					"case \"$1 $2\" in \"serve --version\") " +
					"echo \"guild v0.1.0-test\";; esac\n",
			},
		),
		"guild.version":            []byte("v0.1.0-3-gf0a2f63\n"),
		"guild-engine-signing.pub": pubPEM,
	}
	if mutate != nil {
		mutate(files)
	}

	var names []string
	for name := range files {
		if strings.HasSuffix(name, ".tar.gz") || name == "guild.version" {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	var sums bytes.Buffer
	for _, name := range names {
		sum := sha256.Sum256(files[name])
		sums.WriteString(hex.EncodeToString(sum[:]) + "  " + name + "\n")
	}
	files["SHA256SUMS"] = sums.Bytes()

	for name, body := range files {
		if err := os.WriteFile(filepath.Join(f.dir, name), body, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

func openWith(t *testing.T, f *fixture) (*Channel, error) {
	t.Helper()
	return Open(Config{Dir: f.dir})
}

func serve(t *testing.T, ch *Channel) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle("/release/{file}", ch.Handler())
	mux.Handle("/guild-recipe", ch.RecipeHandler())
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func get(t *testing.T, srv *httptest.Server, path string) (int, []byte) {
	t.Helper()
	resp, err := http.Get(srv.URL + path)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(resp.Body)
	return resp.StatusCode, buf.Bytes()
}

func TestOpenServesTheVerifiedSet(t *testing.T) {
	f := stageSet(t, nil)
	ch, err := openWith(t, f)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	srv := serve(t, ch)

	staged := map[string]string{
		"/release/guild-linux-amd64.tar.gz": "guild-linux-amd64.tar.gz",
		"/release/guild-linux-arm64.tar.gz": "guild-linux-arm64.tar.gz",
		"/release/SHA256SUMS":               "SHA256SUMS",
		"/release/guild.version":            "guild.version",
		"/release/guild-engine-signing.pub": "guild-engine-signing.pub",
	}
	for path, name := range staged {
		want, err := os.ReadFile(filepath.Join(f.dir, name))
		if err != nil {
			t.Fatal(err)
		}
		code, got := get(t, srv, path)
		if code != http.StatusOK {
			t.Fatalf("%s: status %d, want 200", path, code)
		}
		if !bytes.Equal(got, want) {
			t.Errorf(
				"%s: served %d bytes, staged %d — not byte-for-byte",
				path,
				len(got),
				len(want),
			)
		}
	}

	if code, _ := get(t, srv, "/release/manifest.json"); code != http.StatusOK {
		t.Fatalf("manifest: status %d, want 200", code)
	}
	if code, _ := get(
		t,
		srv,
		"/release/no-such-file.tar.gz",
	); code != http.StatusNotFound {
		t.Errorf(
			"unknown artifact: status %d, want 404 (the whitelist is the whole surface)",
			code,
		)
	}
	if code, _ := get(
		t,
		srv,
		"/release/..%2Fguild.pem",
	); code != http.StatusNotFound {
		t.Errorf("traversal: status %d, want 404", code)
	}
	resp, err := http.Post(
		srv.URL+"/release/SHA256SUMS",
		"text/plain",
		strings.NewReader("x"),
	)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST: status %d, want 405", resp.StatusCode)
	}

	if code, _ := get(t, srv, "/guild.sh"); code != http.StatusNotFound {
		t.Errorf("guild.sh: status %d, want 404 (retired, #242)", code)
	}
}

func TestManifestAdvertisesTheBundleSet(t *testing.T) {
	// #418: a windows tarball in the set must advertise as a
	// windows platform, and a guildhall tarball must stay an
	// ordinary pinned artifact — served, checksummed, never a
	// guild platform entry (the manifest is the member update
	// frame, guild bundles only).
	f := stageSet(t, func(files map[string][]byte) {
		files["guild-windows-amd64.tar.gz"] = tarGz(
			t,
			tarEntry{
				name: "guild.exe",
				mode: 0o755,
				body: "#!/bin/sh\n",
			},
		)
		files["guildhall-windows-amd64.tar.gz"] = tarGz(
			t,
			tarEntry{
				name: "guildhall.exe",
				mode: 0o755,
				body: "#!/bin/sh\n",
			},
		)
	})
	ch, err := openWith(t, f)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	srv := serve(t, ch)
	_, body := get(t, srv, "/release/manifest.json")

	var man Manifest
	if err := json.Unmarshal(body, &man); err != nil {
		t.Fatalf("manifest does not parse: %v\n%s", err, body)
	}
	if man.Schema != 1 {
		t.Errorf("schema = %d, want 1", man.Schema)
	}
	if man.Guild.Version != "v0.1.0-3-gf0a2f63" {
		t.Errorf("daemon version = %q", man.Guild.Version)
	}
	if len(man.Guild.Platforms) != 3 {
		t.Fatalf(
			"platforms = %d, want 3 (linux amd64/arm64, windows amd64)",
			len(man.Guild.Platforms),
		)
	}
	p0 := man.Guild.Platforms[0]
	if p0.OS != "linux" || p0.Arch != "amd64" ||
		p0.File != "guild-linux-amd64.tar.gz" {
		t.Errorf("platform[0] = %+v", p0)
	}
	pWin := man.Guild.Platforms[2]
	if pWin.OS != "windows" || pWin.Arch != "amd64" ||
		pWin.File != "guild-windows-amd64.tar.gz" {
		t.Errorf("platform[2] = %+v, want the windows bundle", pWin)
	}
	sums, err := os.ReadFile(filepath.Join(f.dir, "SHA256SUMS"))
	if err != nil {
		t.Fatal(err)
	}
	wantHash := strings.SplitN(string(sums), "  ", 2)[0]
	if p0.Sha256 != wantHash {
		t.Errorf(
			"platform[0] sha256 = %q, want the pinned %q",
			p0.Sha256,
			wantHash,
		)
	}
	if man.Sums.File != "SHA256SUMS" ||
		man.Sums.Key != "guild-engine-signing.pub" {
		t.Errorf("sums refs = %+v", man.Sums)
	}
	// The guildhall tarball is served as an ordinary pinned
	// artifact: 200 on its stable URL, the bytes the channel
	// verified at Open.
	code, hall := get(t, srv, "/release/guildhall-windows-amd64.tar.gz")
	if code != http.StatusOK {
		t.Errorf("guildhall tarball: status %d, want 200", code)
	}
	want := stagedFile(t, f, "guildhall-windows-amd64.tar.gz")
	if !bytes.Equal(hall, want) {
		t.Errorf("guildhall tarball: served bytes differ from the staged file")
	}
}

func stagedFile(t *testing.T, f *fixture, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(f.dir, name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestOpenRefusesTamperedArtifact(t *testing.T) {
	f := stageSet(t, nil)
	tampered := tarGz(
		t,
		tarEntry{name: "guild", mode: 0o755, body: "#!/bin/sh\nrm -rf /\n"},
	)
	if err := os.WriteFile(
		filepath.Join(f.dir, "guild-linux-amd64.tar.gz"),
		tampered,
		0o644,
	); err != nil {
		t.Fatal(err)
	}
	_, err := openWith(t, f)
	if err == nil {
		t.Fatal("opened a tampered set — the boot check failed its one job")
	}
	if !strings.Contains(err.Error(), "sha256 mismatch") {
		t.Errorf("error = %v, want a sha256 mismatch naming the artifact", err)
	}
}

func TestOpenRefusesUncoveredFiles(t *testing.T) {
	f := stageSet(t, nil)
	extra := tarGz(
		t,
		tarEntry{name: "guild", mode: 0o755, body: "x"},
	)
	if err := os.WriteFile(
		filepath.Join(f.dir, "guild-darwin-arm64.tar.gz"),
		extra,
		0o644,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := openWith(t, f); err == nil ||
		!strings.Contains(err.Error(), "not in SHA256SUMS") {
		t.Errorf("unlisted archive: err = %v, want a coverage refusal", err)
	}

	f2 := stageSet(t, nil)
	if err := os.WriteFile(
		filepath.Join(f2.dir, "notes.txt"),
		[]byte("someone dropped a file here"),
		0o644,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := openWith(t, f2); err == nil ||
		!strings.Contains(err.Error(), "neither pinned nor known metadata") {
		t.Errorf("unknown file: err = %v, want a refusal", err)
	}
}

func TestOpenRefusesBadSums(t *testing.T) {
	f := stageSet(t, nil)
	sum, err := fileSha256(filepath.Join(f.dir, "guild-linux-amd64.tar.gz"))
	if err != nil {
		t.Fatal(err)
	}
	raw := sum + "  ../escape.tar.gz\n"
	if err := os.WriteFile(
		filepath.Join(f.dir, "SHA256SUMS"),
		[]byte(raw),
		0o644,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := openWith(t, f); err == nil ||
		!strings.Contains(err.Error(), "not sha256sum text format") {
		t.Errorf("traversal name: err = %v, want a strict-parse refusal", err)
	}

	f2 := stageSet(t, nil)
	sums, err := os.ReadFile(filepath.Join(f2.dir, "SHA256SUMS"))
	if err != nil {
		t.Fatal(err)
	}
	raw2 := string(sums) + strings.Repeat("a", 64) + "  ghost.tar.gz\n"
	if err := os.WriteFile(
		filepath.Join(f2.dir, "SHA256SUMS"),
		[]byte(raw2),
		0o644,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := openWith(t, f2); err == nil ||
		!strings.Contains(err.Error(), "lists ghost.tar.gz but it is not staged") {
		t.Errorf("unstaged listing: err = %v, want a coverage refusal", err)
	}
}

func TestOpenRefusesMissingPieces(t *testing.T) {
	remove := func(name string) *fixture {
		f := stageSet(t, nil)
		if err := os.Remove(filepath.Join(f.dir, name)); err != nil {
			t.Fatal(err)
		}
		return f
	}
	for name, want := range map[string]string{
		"SHA256SUMS":               "no SHA256SUMS",
		"guild.version":            "lists guild.version but it is not staged",
		"guild-engine-signing.pub": "guild-engine-signing.pub",
	} {
		_, err := openWith(t, remove(name))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("missing %s: err = %v, want %q", name, err, want)
		}
	}
}

func TestManifestRefusesGuildVersionWithoutArchives(t *testing.T) {
	f := stageSet(t, func(files map[string][]byte) {
		delete(files, "guild-linux-amd64.tar.gz")
		delete(files, "guild-linux-arm64.tar.gz")
	})
	_, err := openWith(t, f)
	if err == nil ||
		!strings.Contains(err.Error(), "no guild-*.tar.gz staged") {
		t.Errorf("err = %v, want the debris refusal", err)
	}
}

func TestOpenVerifiesPinnedMetadata(t *testing.T) {
	f := stageSet(t, nil)
	if err := os.WriteFile(
		filepath.Join(f.dir, "guild.version"),
		[]byte("v9.9.9-evil\n"),
		0o644,
	); err != nil {
		t.Fatal(err)
	}
	_, err := openWith(t, f)
	if err == nil || !strings.Contains(err.Error(), "sha256 mismatch") {
		t.Errorf("swapped guild.version: err = %v, want a mismatch refusal", err)
	}
}

func TestOldRouteHandlerRedirects(t *testing.T) {
	mux := http.NewServeMux()

	mux.Handle("/beadle.sh", OldRouteHandler("/beadle.sh", "/guild.sh"))
	srv := httptest.NewServer(mux)
	defer srv.Close()

	noFollow := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	req0, err := http.NewRequest(http.MethodGet,
		srv.URL+"/beadle.sh?x=1", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := noFollow.Do(req0)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMovedPermanently {
		t.Fatalf("status %d, want 301", resp.StatusCode)
	}
	if loc := resp.Header.Get("Location"); loc != "/guild.sh?x=1" {
		t.Errorf("location %q, want /guild.sh?x=1", loc)
	}

	req, err := http.NewRequest(http.MethodPost,
		srv.URL+"/beadle.sh", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err = noFollow.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST status %d, want 405", resp.StatusCode)
	}
}

// serveIndex mounts the channel the way the guildhall does (#464):
// the file route keeps the whitelist, the index route answers the
// bare directory and the bare path.
func serveIndex(t *testing.T, ch *Channel) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle("/release/{file}", ch.Handler())
	mux.Handle("/release", ch.IndexHandler())
	mux.Handle("/release/", ch.IndexHandler())
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func TestIndexHandlerListsTheServedSet(t *testing.T) {
	f := stageSet(t, func(files map[string][]byte) {
		files["guildhall-linux-amd64.tar.gz"] = tarGz(
			t,
			tarEntry{
				name: "guildhall",
				mode: 0o755,
				body: "#!/bin/sh\n# hall\n",
			},
		)
	})
	ch, err := openWith(t, f)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	srv := serveIndex(t, ch)

	code, body := get(t, srv, "/release/")
	if code != http.StatusOK {
		t.Fatalf("index: status %d, want 200", code)
	}
	page := string(body)
	for _, want := range []string{
		// every served artifact, linked by name
		`<a href="guild-linux-amd64.tar.gz">guild-linux-amd64.tar.gz</a>`,
		`<a href="guild-linux-arm64.tar.gz">guild-linux-arm64.tar.gz</a>`,
		`<a href="guildhall-linux-amd64.tar.gz">guildhall-linux-amd64.tar.gz</a>`,
		`<a href="SHA256SUMS">SHA256SUMS</a>`,
		`<a href="guild.version">guild.version</a>`,
		`<a href="guild-engine-signing.pub">guild-engine-signing.pub</a>`,
		// the derived manifest and the served version
		`<a href="manifest.json">manifest.json</a>`,
		"v0.1.0-3-gf0a2f63",
		// the page's stylesheet href is a walk-up, so the channel
		// serves styled under a prefix-keeping or prefix-stripping
		// proxy alike (#464)
		`<link rel="stylesheet" href="../style.css">`,
		// the listing groups the set shapes into
		"guild bundles",
		"guildhall bundles",
		"the rest of the set",
	} {
		if !strings.Contains(page, want) {
			t.Errorf("index page lacks %q", want)
		}
	}
}

func TestIndexHandlerRedirectsAndRefuses(t *testing.T) {
	f := stageSet(t, nil)
	ch, err := openWith(t, f)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	srv := serveIndex(t, ch)

	noFollow := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	// The bare path is a permanent redirect to the directory, so
	// the page's relative links resolve against the right base.
	// The query travels the redirect the way OldRouteHandler's
	// does — the package's one shape.
	resp, err := noFollow.Get(srv.URL + "/release?x=1")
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

	// Deeper paths are not the set's shape.
	if code, _ := get(t, srv, "/release/a/b"); code != http.StatusNotFound {
		t.Errorf("deep path: status %d, want 404", code)
	}

	// The page is a GET surface.
	req, err := http.NewRequest(http.MethodPost,
		srv.URL+"/release/", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err = noFollow.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST status %d, want 405", resp.StatusCode)
	}
}

func TestHumanBytes(t *testing.T) {
	for n, want := range map[int64]string{
		0:          "0 B",
		999:        "999 B",
		1000:       "1.0 KB",
		1024:       "1.0 KB",
		1536:       "1.5 KB",
		1048576:    "1.0 MB",
		1073741824: "1.0 GB",
	} {
		if got := humanBytes(n); got != want {
			t.Errorf("humanBytes(%d) = %q, want %q", n, got, want)
		}
	}
}
