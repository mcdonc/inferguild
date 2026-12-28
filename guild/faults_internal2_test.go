package main

import (
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mcdonc/inferguild/guild/internal/engine"
	"github.com/mcdonc/inferguild/protocol"
)

// joinMint's call failure: a hall URL the request builder cannot
// parse fails the call, and the verb reports it.
func TestJoinMintBadURL(t *testing.T) {
	code := joinMint(discardLog(), "://bad", "inv_1", "someone")
	if code != 1 {
		t.Fatalf("bad URL: exit %d, want 1", code)
	}
}

// promptDefault's two silences: an empty line and a closed stream
// both read as the default, never as an empty name.
func TestPromptDefaultSilences(t *testing.T) {
	// An empty line.
	oldIn := os.Stdin
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdin = r
	go func() { _, _ = w.WriteString("\n"); _ = w.Close() }()
	if got := promptDefault("name", "def"); got != "def" {
		t.Errorf("empty line: %q, want the default", got)
	}
	os.Stdin = oldIn
	_ = r.Close()

	// A closed stream: the read errors with nothing read.
	r2, w2, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdin = r2
	_ = w2.Close()
	if got := promptDefault("name", "def"); got != "def" {
		t.Errorf("closed stream: %q, want the default", got)
	}
	os.Stdin = oldIn
	_ = r2.Close()
}

// setupPrint of a value the encoder cannot carry: the failure is
// named on stderr, and the process does not die.
func TestSetupPrintUnencodable(t *testing.T) {
	oldErr := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = w
	setupPrint(map[string]float64{"rate": math.NaN()})
	_ = w.Close()
	os.Stderr = oldErr
	buf := make([]byte, 4096)
	n, _ := r.Read(buf)
	if !strings.Contains(string(buf[:n]), "not encodable") {
		t.Errorf("stderr = %q, want the encodability refusal", string(buf[:n]))
	}
	_ = r.Close()
}

// The engine's model list with an empty id: the probe skips it
// rather than advertising a nameless model.
func TestProbeServedSkipsEmptyID(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(
				`{"data":[{"id":"","max_model_len":9},` +
					`{"id":"m","max_model_len":8}]}`))
		}))
	defer srv.Close()
	models, err := probeServed(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if len(models) != 1 || models[0].ID != "m" {
		t.Fatalf("models = %+v, want only the named one", models)
	}
}

// pickMount's shorter-destination skip: the longest bind destination
// that contains the engine path wins, and a shorter one never
// displaces it.
func TestPickMountSkipsShorter(t *testing.T) {
	enginePath := "/a/b/c/d/engine.json"
	mounts := []containerMount{
		{Type: "bind", Source: "/s1", Destination: "/a/b/c/d", Container: "c1"},
		{Type: "bind", Source: "/s2", Destination: "/x", Container: "c2"},
	}
	host, container, ok := pickMount(enginePath, mounts)
	if !ok || host != "/s1/engine.json" || container != "c1" {
		t.Fatalf("pick = %q %q %v, want the longer destination", host, container, ok)
	}
}

// The owner helpers' floors: a path with no owner reads as unknown,
// and the directory walk bottoms out at the root and at ".".
func TestOwnerHelpers(t *testing.T) {
	// A real file reads as its owner.
	f := filepath.Join(t.TempDir(), "owned")
	if err := os.WriteFile(f, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if uid, gid := fileOwner(f); uid != os.Getuid() || gid != os.Getgid() {
		t.Errorf("fileOwner = %d/%d, want %d/%d",
			uid, gid, os.Getuid(), os.Getgid())
	}
	// A path with no owner of its own falls back to its parent's.
	dir := t.TempDir()
	if uid, gid := fileOwner(filepath.Join(dir, "gone")); uid != os.Getuid() ||
		gid != os.Getgid() {
		t.Errorf("fileOwner = %d/%d, want the parent's owner", uid, gid)
	}
	if got := dirOfPath("/a/b"); got != "/a" {
		t.Errorf("dirOfPath(/a/b) = %q", got)
	}
	if got := dirOfPath("/a"); got != "/" {
		t.Errorf("dirOfPath(/a) = %q", got)
	}
	if got := dirOfPath("relative"); got != "." {
		t.Errorf("dirOfPath(relative) = %q", got)
	}
}

// The engine file's own validators: a nil tripwire list checks
// nothing, a duplicate model id refuses, and a model with no url
// and no shared url refuses.
func TestEngineFileValidators(t *testing.T) {
	f := engineFile{
		Identity: "llama.cpp b1", URL: "http://e",
		Models: []engine.ModelSpec{{ID: "m"}},
	}
	if err := f.checkEngineHosts("/p", nil); err != nil {
		t.Errorf("nil tripwire: %v", err)
	}
	dup := engineFile{
		Identity: "llama.cpp b1", URL: "http://e",
		Models: []engine.ModelSpec{
			{ID: "m", Container: "gguf", Path: "/models"},
			{ID: "m", Container: "gguf", Path: "/models"},
		},
	}
	if err := f.checkModes("/p"); err != nil {
		t.Fatalf("checkModes: %v", err)
	}
	if err := validateBootPath(&dup, "/p"); err == nil ||
		!strings.Contains(err.Error(), "duplicate") {
		t.Errorf("duplicate: %v", err)
	}
	noURL := engineFile{
		Identity: "llama.cpp b1",
		Models:   []engine.ModelSpec{{ID: "m"}},
	}
	if err := noURL.validateModels("/p"); err == nil ||
		!strings.Contains(err.Error(), "names no url") {
		t.Errorf("no url: %v", err)
	}
}

// resolveIdentity's state-dir faults: an unreadable parent, an
// uncreatable dir, and an identity file that is not one.
func TestResolveIdentityFaults2(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads through 0000 modes")
	}
	// The parent is unreadable: the stat fails before NotExist.
	locked := t.TempDir()
	if err := os.Chmod(locked, 0000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0700) })
	if _, err := resolveIdentity(filepath.Join(locked, "state")); err == nil ||
		!strings.Contains(err.Error(), "state dir") {
		t.Errorf("unreadable parent: %v", err)
	}
	// The parent is read-only: the mkdir fails.
	ro := t.TempDir()
	if err := os.Chmod(ro, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(ro, 0700) })
	if _, err := resolveIdentity(filepath.Join(ro, "state")); err == nil ||
		!strings.Contains(err.Error(), "state dir") {
		t.Errorf("read-only parent: %v", err)
	}
	// The identity file is not one: the creds open fails, and the
	// error is the plain one.
	dir := t.TempDir()
	if err := os.WriteFile(
		filepath.Join(dir, "node.json"), []byte("not creds"), 0600,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveIdentity(dir); err == nil {
		t.Error("garbage node.json resolved")
	}
}

// writeConfig's boot-path refusal: a config with no identity never
// reaches the disk.
func TestWriteConfigNoIdentity(t *testing.T) {
	dir := t.TempDir()
	_, err := writeConfig(writeInput{
		id: "m", container: "gguf", path: "weights", quant: "q4_0",
		context:    8192,
		engineURL:  "http://e",
		identity:   "",
		state:      dir,
		enginePath: filepath.Join(dir, "engine.json"),
	})
	if err == nil || !strings.Contains(err.Error(), "no identity") {
		t.Fatalf("no identity: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(dir, "engine.json")); statErr == nil {
		t.Error("the config was written despite the refusal")
	}
}

// dialPath's custom-path arm: a socket that is not the state dir's
// default travels as given.
func TestDialPathCustom(t *testing.T) {
	got := dialPath("/custom/guild.sock", "/state")
	if got != "/custom/guild.sock" {
		t.Errorf("dialPath = %q", got)
	}
}

// readSecret on a stream that is not a terminal: the masked read
// fails, and the failure names the prompt.
func TestReadSecretPipeFails(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	// The read end is closed before the read: the read fails with
	// a plain I/O error, and the failure names the prompt.
	_ = r.Close()
	key, err := readSecret(r, "member token")
	_ = w.Close()
	if err == nil || !strings.Contains(err.Error(), "read the member token") {
		t.Fatalf("closed pipe: %q %v", key, err)
	}
}

// The persisted catalog's own document: the version and the models
// ride the wire shape the verbs read.
func TestPersistedCatalogShape(t *testing.T) {
	b, err := json.Marshal(persistedCatalog{
		CatalogVersion: 3,
		Signature:      "sig",
		Catalog:        protocol.Catalog{Models: []protocol.ModelEntry{{ID: "m"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"catalog_version":3`) {
		t.Errorf("persisted = %s", b)
	}
}

// The loose-token note's stat arm: a config path that cannot be
// stat'd carries no note.
func TestLooseTokenNoteStatFails(t *testing.T) {
	cfg := &memberConfig{token: "mt_secret"}
	if got := looseTokenNote(cfg, "/nonexistent-member-config"); got != "" {
		t.Errorf("note = %q, want none", got)
	}
}

// The misplaced-config note: the documented path compared against
// itself carries no note.
func TestMisplacedConfigNoteDocumented(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	doc := documentedMemberConfigPath()
	if doc == "" {
		t.Skip("no documented member config path")
	}
	if got := misplacedConfigNote(doc); got != "" {
		t.Errorf("note = %q, want none", got)
	}
}

// checkSet's last refusal: a directory that holds no set for the
// container, and no snapshot to resolve.
func TestCheckSetNoSet(t *testing.T) {
	_, err := checkSet("gguf", t.TempDir(), "")
	if err == nil || !strings.Contains(err.Error(), "no gguf file") {
		t.Fatalf("empty dir: %v", err)
	}
}

// walkDirs' faults: an unreadable subdirectory is skipped, and a
// depth of zero lists only the root.
func TestWalkDirsFaults(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads through 0000 modes")
	}
	root := t.TempDir()
	locked := filepath.Join(root, "locked")
	if err := os.Mkdir(locked, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0700) })
	dirs, _ := walkDirs(root, 2, 10)
	// The unreadable directory lists as an entry; its contents are
	// never walked (the read-error callback swallows it).
	found := false
	for _, d := range dirs {
		if d == locked {
			found = true
		}
		if strings.Contains(d, "locked/") {
			t.Errorf("the unreadable directory's contents were walked: %v", dirs)
		}
	}
	if !found {
		t.Errorf("the directory entry itself is missing: %v", dirs)
	}
	// Depth zero: a grandchild (rel carries a separator) is
	// skipped; the root and its direct children list.
	root2 := t.TempDir()
	deep := filepath.Join(root2, "sub", "deep")
	if err := os.MkdirAll(deep, 0755); err != nil {
		t.Fatal(err)
	}
	dirs, _ = walkDirs(root2, 0, 10)
	for _, d := range dirs {
		if strings.Contains(d, "deep") {
			t.Errorf("the grandchild was listed at depth 0: %v", dirs)
		}
	}
	if len(dirs) != 2 {
		t.Errorf("dirs = %v, want the root and its child", dirs)
	}
}

// readMemberTokenFile's read failure: a directory opens fine, and
// reading it fails.
func TestReadMemberTokenFileReadFails(t *testing.T) {
	if _, err := readMemberTokenFile(t.TempDir()); err == nil ||
		!strings.Contains(err.Error(), "reading the token file") {
		t.Fatalf("directory as token file: %v", err)
	}
}

// The URL appliers' empty-url arms: an empty url moves nothing and
// warns nothing.
func TestApplyURLEmptyArms(t *testing.T) {
	cfg := &engineFile{URL: "http://old"}
	res := &setupWriteResult{}
	applyURL(cfg, "", res)
	if cfg.URL != "http://old" || len(res.Warnings) != 0 {
		t.Errorf("applyURL(\"\") moved the URL: %+v", cfg)
	}
	spec := &engine.ModelSpec{}
	applyModelURL(cfg, spec, "", res)
	if spec.URL != "" || len(res.Warnings) != 0 {
		t.Errorf("applyModelURL(\"\") moved the model URL: %+v", spec)
	}
	cfg.Models = []engine.ModelSpec{{ID: "m"}}
	if got := dropResolvedTo(cfg, ""); got != nil {
		t.Errorf("dropResolvedTo(\"\") = %v, want nil", got)
	}
}
