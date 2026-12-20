package release

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/mcdonc/inferguild/internal/catalog"
)

// A staged fixture is CI's product shape: guild tarballs per
// platform, one engine bundle per backend, CI's version map, the
// guild version stamp, the public half, and engine-sign.sh's
// SHA256SUMS + signature — everything Open demands, signed by the
// fixture's own guild key. The mutate hook rewrites the staged set
// before the sums are built, which is how the tamper scenarios
// produce their broken dirs without a second staging path.

type fixture struct {
	dir     string
	keyPath string
	priv    ed25519.PrivateKey
	pub     ed25519.PublicKey
}

type tarEntry struct {
	name string
	mode int64
	body string
}

// tarGz builds one archive in memory: the release dir's artifacts
// are real tarballs, hashed and served as-is.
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

// stageSet stages a complete, correctly signed release set. mutate
// runs after the artifacts exist but before the sums are built, so a
// scenario can reshape the set the sums will cover. Mutations that
// must break already-signed bytes are applied after stageSet
// returns, with a plain file write.
func stageSet(t *testing.T, mutate func(files map[string][]byte)) *fixture {
	t.Helper()
	f := &fixture{dir: t.TempDir()}
	f.keyPath = filepath.Join(t.TempDir(), "guild.pem")
	pubPEM, err := catalog.GenerateKey(f.keyPath)
	if err != nil {
		t.Fatal(err)
	}
	if f.priv, err = catalog.LoadPrivateKey(f.keyPath); err != nil {
		t.Fatal(err)
	}
	if f.pub, err = parsePubPEM(t, pubPEM); err != nil {
		t.Fatal(err)
	}

	files := map[string][]byte{
		"guild-linux-amd64.tar.gz": tarGz(
			t,
			tarEntry{
				name: "guild",
				mode: 0o755,
				body: "#!/bin/sh\n" +
					"case \"$1 $2\" in \"serve -version\") " +
					"echo \"guild v0.1.0-test\";; esac\n",
			},
		),
		"guild-linux-arm64.tar.gz": tarGz(
			t,
			tarEntry{
				name: "guild",
				mode: 0o755,
				body: "#!/bin/sh\n" +
					"case \"$1 $2\" in \"serve -version\") " +
					"echo \"guild v0.1.0-test\";; esac\n",
			},
		),
		"guild.version":            []byte("v0.1.0-3-gf0a2f63\n"),
		"guild-engine-signing.pub": pubPEM,
	}
	if mutate != nil {
		mutate(files)
	}

	// engine-sign.sh's contract: one sha256sum text line per pinned
	// file — the archives plus the guild version stamp — sorted by
	// name; the ed25519 signature over the exact bytes.
	var names []string
	for name := range files {
		if strings.HasSuffix(name, ".tar.gz") || name == "guild.version" {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	var sums bytes.Buffer
	for _, name := range names {
		sum := sha256.Sum256(files[name])
		sums.WriteString(hex.EncodeToString(sum[:]) + "  " + name + "\n")
	}
	files["SHA256SUMS"] = sums.Bytes()
	files["SHA256SUMS.sig"] = ed25519.Sign(f.priv, sums.Bytes())

	for name, body := range files {
		if err := os.WriteFile(filepath.Join(f.dir, name), body, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

// parsePubPEM parses GenerateKey's returned PEM into the key —
// fixture code shares the production parser's judgment.
func parsePubPEM(t *testing.T, pemBytes []byte) (ed25519.PublicKey, error) {
	t.Helper()
	blk, _ := pem.Decode(pemBytes)
	if blk == nil {
		t.Fatal("fixture pub pem does not decode")
	}
	k, err := x509.ParsePKIXPublicKey(blk.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	pub, ok := k.(ed25519.PublicKey)
	if !ok {
		t.Fatalf("fixture pub pem holds a %T key", k)
	}
	return pub, nil
}

// openWith is Open at the fixture's dir and key.
func openWith(t *testing.T, f *fixture) (*Channel, error) {
	t.Helper()
	return Open(Config{Dir: f.dir, KeyPath: f.keyPath})
}

// serve mounts the channel the way guildhall main does and returns
// the test server (its URL is the stamped origin).
func serve(t *testing.T, ch *Channel) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle("/release/{file}", ch.Handler())
	mux.Handle("/guild.sh", ch.InstallerHandler("https://hall.example"))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// get fetches one path from the server.
func get(t *testing.T, srv *httptest.Server, path string) (int, []byte) {
	t.Helper()
	resp, err := http.Get(srv.URL + path) //nolint:noctx // test helper
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(resp.Body)
	return resp.StatusCode, buf.Bytes()
}

// TestOpenServesTheVerifiedSet is the channel's happy path: the set
// opens, every artifact is served byte-for-byte what CI staged, the
// manifest advertises exactly the staged bundles, and the installer
// carries the hall's origin instead of the placeholder.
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
		"/release/SHA256SUMS.sig":           "SHA256SUMS.sig",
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

	// manifest.json is asserted in TestOpenServesTheVerifiedSet.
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
	) //nolint:noctx // test
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST: status %d, want 405", resp.StatusCode)
	}

	code, script := get(t, srv, "/guild.sh")
	if code != http.StatusOK {
		t.Fatalf("guild.sh: status %d, want 200", code)
	}
	if !strings.Contains(string(script), "https://hall.example") ||
		strings.Contains(string(script), OriginPlaceholder) {
		t.Error(
			"guild.sh: the origin was not stamped in (or the placeholder leaked)",
		)
	}
}

// TestManifestAdvertisesTheBundleSet pins the advertisement other
// tools compare against: the guild version, every platform and
// backend with its stable file, the signed hash, and the sums refs.
func TestManifestAdvertisesTheBundleSet(t *testing.T) {
	f := stageSet(t, nil)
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
	if len(man.Guild.Platforms) != 2 {
		t.Fatalf(
			"platforms = %d, want 2 (amd64, arm64)",
			len(man.Guild.Platforms),
		)
	}
	p0 := man.Guild.Platforms[0]
	if p0.OS != "linux" || p0.Arch != "amd64" ||
		p0.File != "guild-linux-amd64.tar.gz" {
		t.Errorf("platform[0] = %+v", p0)
	}
	sums, err := os.ReadFile(filepath.Join(f.dir, "SHA256SUMS"))
	if err != nil {
		t.Fatal(err)
	}
	wantHash := strings.SplitN(string(sums), "  ", 2)[0]
	if p0.Sha256 != wantHash {
		t.Errorf(
			"platform[0] sha256 = %q, want the signed %q",
			p0.Sha256,
			wantHash,
		)
	}
	if man.Sums.File != "SHA256SUMS" || man.Sums.Sig != "SHA256SUMS.sig" ||
		man.Sums.Key != "guild-engine-signing.pub" {
		t.Errorf("sums refs = %+v", man.Sums)
	}
}

// TestOpenRefusesTamperedArtifact is the boot-time integrity rule:
// what CI signed is byte-for-byte what the dir holds, or the channel
// never opens.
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

// TestOpenRefusesForeignSignature is the same-key-as-the-catalog
// assertion: a set signed by any other key does not verify against
// the guild key, even when its hashes are self-consistent.
func TestOpenRefusesForeignSignature(t *testing.T) {
	f := stageSet(t, nil)
	sums, err := os.ReadFile(filepath.Join(f.dir, "SHA256SUMS"))
	if err != nil {
		t.Fatal(err)
	}
	otherKey := filepath.Join(t.TempDir(), "other.pem")
	if _, err := catalog.GenerateKey(otherKey); err != nil {
		t.Fatal(err)
	}
	other, err := catalog.LoadPrivateKey(otherKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(
		filepath.Join(f.dir, "SHA256SUMS.sig"),
		ed25519.Sign(other, sums),
		0o644,
	); err != nil {
		t.Fatal(err)
	}
	_, err = openWith(t, f)
	if err == nil {
		t.Fatal("opened a set signed by a foreign key")
	}
	if !strings.Contains(err.Error(), "does not verify") {
		t.Errorf("error = %v, want a signature refusal", err)
	}
}

// TestOpenRefusesForeignPinnedPub pins the member-side protection:
// the staged public half is what the installer hands to guilds as
// the catalog trust root, so it must be this guildhall's own key.
func TestOpenRefusesForeignPinnedPub(t *testing.T) {
	otherKey := filepath.Join(t.TempDir(), "other.pem")
	foreignPub, err := catalog.GenerateKey(otherKey)
	if err != nil {
		t.Fatal(err)
	}
	f := stageSet(t, func(files map[string][]byte) {
		files["guild-engine-signing.pub"] = foreignPub
	})
	_, err = openWith(t, f)
	if err == nil {
		t.Fatal("opened a set pinning a foreign public half")
	}
	if !strings.Contains(err.Error(), "not this guildhall's key") {
		t.Errorf("error = %v, want a foreign-trust-root refusal", err)
	}
}

// TestOpenRefusesUncoveredFiles pins the flat-set rule: an archive
// outside SHA256SUMS and an unknown non-metadata file each refuse
// the dir — a release dir is CI's staged set or it is nothing.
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

// TestOpenRefusesBadSums pins the strict sums parse: a traversal
// name and a self-referential signature line each refuse the set.
func TestOpenRefusesBadSums(t *testing.T) {
	f := stageSet(t, nil)
	sum, err := fileSha256(filepath.Join(f.dir, "guild-linux-amd64.tar.gz"))
	if err != nil {
		t.Fatal(err)
	}
	raw := sum + "  ../escape.tar.gz\n"
	sig := ed25519.Sign(f.priv, []byte(raw))
	if err := os.WriteFile(
		filepath.Join(f.dir, "SHA256SUMS"),
		[]byte(raw),
		0o644,
	); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(
		filepath.Join(f.dir, "SHA256SUMS.sig"),
		sig,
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
	raw2 := string(sums) + strings.Repeat("a", 64) + "  SHA256SUMS.sig\n"
	sig2 := ed25519.Sign(f2.priv, []byte(raw2))
	if err := os.WriteFile(
		filepath.Join(f2.dir, "SHA256SUMS"),
		[]byte(raw2),
		0o644,
	); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(
		filepath.Join(f2.dir, "SHA256SUMS.sig"),
		sig2,
		0o644,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := openWith(t, f2); err == nil ||
		!strings.Contains(err.Error(), "must not list its own signature") {
		t.Errorf("self-listed sig: err = %v, want a refusal", err)
	}
}

// TestOpenRefusesMissingPieces walks the incomplete-set cases: no
// sums, no signature, and no guild version stamp.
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
		"SHA256SUMS.sig":           "no SHA256SUMS.sig",
		"guild.version":            "lists guild.version but it is not staged",
		"guild-engine-signing.pub": "(CI stages it beside the artifacts)",
	} {
		_, err := openWith(t, remove(name))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("missing %s: err = %v, want %q", name, err, want)
		}
	}
}

// TestManifestRefusesGuildVersionWithoutArchives pins the staging
// debris rule: a guild.version with no daemon tarballs is a half
// stage, not a set.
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

// TestOpenVerifiesPinnedMetadata pins the version stamp's
// integrity: guild.version is pinned in SHA256SUMS (a current
// engine-sign.sh), so a swapped stamp refuses the boot — the
// manifest and the update checks only read pinned facts.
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

// TestInstallerHandlerNeverStampsAnUnsafeBase pins the stamp-site
// guard: an empty or shell-unsafe base leaves the placeholder in the
// served script, which then demands an explicit URL — operator-typed
// code never ships to a member's root shell.
func TestInstallerHandlerNeverStampsAnUnsafeBase(t *testing.T) {
	f := stageSet(t, nil)
	ch, err := openWith(t, f)
	if err != nil {
		t.Fatal(err)
	}
	for name, base := range map[string]string{
		"empty":     "",
		"injection": "https://hall.example/$(reboot)",
	} {
		t.Run(name, func(t *testing.T) {
			mux := http.NewServeMux()
			mux.Handle("/guild.sh", ch.InstallerHandler(base))
			srv := httptest.NewServer(mux)
			t.Cleanup(srv.Close)

			code, body := get(t, srv, "/guild.sh")
			if code != http.StatusOK {
				t.Fatalf("status %d, want 200", code)
			}
			if !strings.Contains(string(body), OriginPlaceholder) {
				t.Error(
					"the placeholder is gone — the script cannot demand an explicit URL",
				)
			}
			if base != "" && strings.Contains(string(body), "$(reboot)") {
				t.Error("the unsafe base reached the served script")
			}
		})
	}
}

var _ = http.MethodGet // keep the net/http import if fixture helpers grow

// TestOldRouteHandlerRedirects pins the rename's compat routes
// (#157): the old URL answers 301 naming the new one, the query
// string survives, and non-GET methods are refused — a pre-rename
// invite link must land on the new artifact, never a 404.
func TestOldRouteHandlerRedirects(t *testing.T) {
	mux := http.NewServeMux()
	// Only the old name mounts the redirect — the real server
	// mounts the installer at the new one, and a redirect handler
	// on every path would loop on its own target.
	mux.Handle("/beadle.sh", OldRouteHandler("/beadle.sh", "/guild.sh"))
	srv := httptest.NewServer(mux)
	defer srv.Close()

	// A redirect-following client would chase the 301 into the
	// mux's 404 and hide the answer; this one reports the redirect
	// itself.
	noFollow := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	req0, err := http.NewRequest(http.MethodGet,
		srv.URL+"/beadle.sh?x=1", nil) //nolint:noctx // test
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
		srv.URL+"/beadle.sh", nil) //nolint:noctx // test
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
