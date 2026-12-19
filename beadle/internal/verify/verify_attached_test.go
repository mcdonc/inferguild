package verify_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/beadle/internal/verify"
	"github.com/mcdonc/inferguild/internal/catalog"
	"github.com/mcdonc/inferguild/protocol"
)

// TestAttachedModelVerifiesDeclared pins the declared rung (#84,
// #79's ladder): a path-less URL-mode model has no local artifact,
// so the catalog pass never fetches or hashes — and it still
// verifies, at the catalog's word alone: ok with an empty digest and
// artifact, the ad's assurance field declared. Routing is the
// guildhall's policy floor's call, not this gate's.
func TestAttachedModelVerifiesDeclared(t *testing.T) {
	f := newFixture(t)
	fetched := 0
	store, err := verify.New(verify.Config{
		KeyPath: filepath.Join(f.dir, "guild.pub"),
		Build:   0,
		Models:  []verify.ModelLoc{{ID: "mock-8b-q4", Attached: true}},
		Fetch: func(url, dest string) error {
			fetched++
			return fmt.Errorf(
				"attach mode must never fetch: %s -> %s",
				url,
				dest,
			)
		},
		Hash: f.hashes.hash,
		Log:  discardLogger(),
	})
	if err != nil {
		t.Fatalf("verify.New: %v", err)
	}
	signed := f.mustSign(1, f.entries)
	passes := store.Passes()
	if err := store.SetCatalog(
		signed.Version,
		signed.Catalog,
		signed.Signature,
	); err != nil {
		t.Fatalf("SetCatalog: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if !store.WaitPass(ctx, passes) {
		t.Fatal("the verification pass never landed")
	}
	digest, artifact, assurance, ok := store.Verified("mock-8b-q4")
	if !ok {
		t.Fatal(
			"a cataloged attached model did not verify at the declared rung",
		)
	}
	if digest != "" || artifact != "" {
		t.Errorf(
			"declared verification named digest %q artifact %q — want both empty: "+
				"nothing was hashed or loaded",
			digest,
			artifact,
		)
	}
	if assurance != protocol.AssuranceDeclared {
		t.Errorf("assurance = %q, want declared", assurance)
	}
	if fetched != 0 {
		t.Errorf(
			"the verifier fetched %d shard(s) for an attached model — attach mode "+
				"must never fetch",
			fetched,
		)
	}

	// The intersection rule (#79): the catalog's word is the whole
	// claim, so an uncataloged attached model still refuses — never
	// advertised, whatever the engine's health says.
	store2, err := verify.New(verify.Config{
		KeyPath: filepath.Join(f.dir, "guild.pub"),
		Build:   0,
		Models:  []verify.ModelLoc{{ID: "not-in-catalog", Attached: true}},
		Fetch: func(url, dest string) error {
			return fmt.Errorf("attach mode must never fetch")
		},
		Hash: f.hashes.hash,
		Log:  discardLogger(),
	})
	if err != nil {
		t.Fatalf("verify.New: %v", err)
	}
	passes = store2.Passes()
	if err := store2.SetCatalog(
		signed.Version,
		signed.Catalog,
		signed.Signature,
	); err != nil {
		t.Fatalf("SetCatalog: %v", err)
	}
	ctx2, cancel2 := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel2()
	if !store2.WaitPass(ctx2, passes) {
		t.Fatal("the second pass never landed")
	}
	if _, _, _, ok := store2.Verified("not-in-catalog"); ok {
		t.Error(
			"an uncataloged attached model verified — the intersection gate is not " +
				"fail-closed",
		)
	}
}

// TestAttachedContainerVerifiesHashed pins the container lane
// (#89): an attached model that declares which catalog container
// its engine loads (and where it lies) verifies hash-verified —
// the set's manifest digest, no artifact (nothing spawns), and
// never a fetch: the bytes are hashed where they lie, and a missing
// set file is a refusal, not a download.
func TestAttachedContainerVerifiesHashed(t *testing.T) {
	f := newFixture(t)
	snap := filepath.Join(f.dir, "snapshot")
	if err := os.Mkdir(snap, 0o755); err != nil {
		t.Fatal(err)
	}
	index := []byte(
		`{"model-00001-of-00002.safetensors": {"weight_map": "a stand-in index"}}`,
	)
	shardA := append([]byte(nil), weights...)
	shardB := []byte("the second shard's filler bytes")
	for name, b := range map[string][]byte{
		"model.safetensors.index.json":     index,
		"model-00001-of-00002.safetensors": shardA,
		"model-00002-of-00002.safetensors": shardB,
	} {
		if err := os.WriteFile(filepath.Join(snap, name), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	sha := func(b []byte) string {
		sum := sha256.Sum256(b)
		return hex.EncodeToString(sum[:])
	}
	set := protocol.ArtifactSet{
		Format: "safetensors",
		Files: []protocol.ModelFile{
			{
				Name:   "model.safetensors.index.json",
				SHA256: sha(index),
				Bytes:  int64(len(index)),
			},
			{
				Name:   "model-00001-of-00002.safetensors",
				SHA256: sha(shardA),
				Bytes:  int64(len(shardA)),
			},
			{
				Name:   "model-00002-of-00002.safetensors",
				SHA256: sha(shardB),
				Bytes:  int64(len(shardB)),
			},
		},
	}

	fetched := 0
	newStore := func(model string) *verify.Store {
		t.Helper()
		store, err := verify.New(verify.Config{
			KeyPath:  filepath.Join(f.dir, "guild.pub"),
			Build:    0,
			Attached: true,
			Models: []verify.ModelLoc{
				{ID: "mock-8b-q4", Base: snap, Container: model},
			},
			Fetch: func(url, dest string) error {
				fetched++
				return fmt.Errorf(
					"attach mode must never fetch: %s -> %s",
					url,
					dest,
				)
			},
			Hash: f.hashes.hash,
			Log:  discardLogger(),
		})
		if err != nil {
			t.Fatalf("verify.New: %v", err)
		}
		return store
	}
	accept := func(store *verify.Store, entries []protocol.ModelEntry) {
		t.Helper()
		doc := catalog.Document{Version: 1, Models: entries}
		signed, err := catalog.Sign(doc, f.priv)
		if err != nil {
			t.Fatalf("catalog.Sign: %v", err)
		}
		passes := store.Passes()
		if err := store.SetCatalog(
			signed.Version,
			signed.Catalog,
			signed.Signature,
		); err != nil {
			t.Fatalf("SetCatalog: %v", err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if !store.WaitPass(ctx, passes) {
			t.Fatal("the verification pass never landed")
		}
	}

	// The happy lane: every set file hashed in place, the ad carries
	// the set's digest at the byte rung.
	entries := deepCopyEntries(f.entries)
	entries[0].Artifacts = []protocol.ArtifactSet{set}
	store := newStore("safetensors")
	accept(store, entries)
	digest, artifact, assurance, ok := store.Verified("mock-8b-q4")
	if !ok {
		t.Fatal("a declared container set did not verify")
	}
	want, _ := catalog.FilesDigest(set.Files)
	if digest != want {
		t.Errorf("digest = %q, want the set's manifest digest %q", digest, want)
	}
	if artifact != "" {
		t.Errorf(
			"artifact = %q, want empty: nothing spawns in attach mode",
			artifact,
		)
	}
	if assurance != protocol.AssuranceHashVerified {
		t.Errorf(
			"assurance = %q, want hash-verified: the declared bytes were hashed",
			assurance,
		)
	}
	if fetched != 0 {
		t.Errorf(
			"the verifier fetched %d file(s) for a declared container — attach mode "+
				"must never fetch",
			fetched,
		)
	}

	// The guildhall's half of the gate: the digest the ad carries is
	// the signed set's, so #44's recomputation answers yes.
	attested, _ := catalog.FilesDigest(entries[0].Artifacts[0].Files)
	if attested != digest {
		t.Errorf(
			"attestation candidate %q does not match the ad's digest %q",
			attested,
			digest,
		)
	}

	// A missing set file refuses the model — the container must be
	// on disk, and the fetch that would fill the hole never runs.
	if err := os.Remove(
		filepath.Join(snap, "model-00002-of-00002.safetensors"),
	); err != nil {
		t.Fatal(err)
	}
	store = newStore("safetensors")
	accept(store, entries)
	if _, _, _, ok := store.Verified("mock-8b-q4"); ok {
		t.Fatal("a container with a missing shard verified")
	}
	if fetched != 0 {
		t.Errorf(
			"the missing shard was fetched %d time(s) — attach mode never fetches",
			fetched,
		)
	}

	// A tampered shard refuses the model.
	if err := os.WriteFile(
		filepath.Join(snap, "model-00002-of-00002.safetensors"),
		[]byte("substituted bytes"),
		0o644,
	); err != nil {
		t.Fatal(err)
	}
	store = newStore("safetensors")
	accept(store, entries)
	if _, _, _, ok := store.Verified("mock-8b-q4"); ok {
		t.Fatal("a tampered container shard verified")
	}

	// Naming a container the entry does not carry refuses the model:
	// the declaration is the whole lane, and the wrong format is no
	// format at all.
	store = newStore("rad")
	accept(store, entries)
	if _, _, _, ok := store.Verified("mock-8b-q4"); ok {
		t.Fatal(
			"a model verified against a container format its entry does not carry",
		)
	}

	// One-file containers verify the same lane: a .rad container and
	// a second GGUF are hashed in place like the safetensors set.
	rad := []byte("the radiance container's bytes")
	if err := os.WriteFile(
		filepath.Join(snap, "mock-8b-q4.rad"),
		rad,
		0o644,
	); err != nil {
		t.Fatal(err)
	}
	entries[0].Artifacts = append(
		entries[0].Artifacts,
		protocol.ArtifactSet{Format: "rad", Files: []protocol.ModelFile{
			{Name: "mock-8b-q4.rad", SHA256: sha(rad), Bytes: int64(len(rad))},
		}},
	)
	store = newStore("rad")
	accept(store, entries)
	digest, _, assurance, ok = store.Verified("mock-8b-q4")
	if !ok || assurance != protocol.AssuranceHashVerified {
		t.Fatalf(
			"a .rad container did not verify hash-verified (ok=%v assurance=%q)",
			ok,
			assurance,
		)
	}
	want, _ = catalog.FilesDigest(entries[0].Artifacts[1].Files)
	if digest != want {
		t.Errorf(".rad digest = %q, want %q", digest, want)
	}
}

// TestAttachedPathLaneNeverFetches pins the honesty rule on the
// plain attached hash lane too: an attach config that names a local
// weights path hashes what lies there, and a missing shard is a
// refusal — never a download that would vouch for weights the
// member's engine never loaded.
func TestAttachedPathLaneNeverFetches(t *testing.T) {
	f := newFixture(t)
	if err := os.Remove(f.file); err != nil {
		t.Fatal(err)
	}
	fetched := 0
	store, err := verify.New(verify.Config{
		KeyPath:  filepath.Join(f.dir, "guild.pub"),
		Build:    0,
		Attached: true,
		Models:   []verify.ModelLoc{{ID: "mock-8b-q4", Base: f.file}},
		Fetch: func(url, dest string) error {
			fetched++
			return fmt.Errorf(
				"attach mode must never fetch: %s -> %s",
				url,
				dest,
			)
		},
		Hash: f.hashes.hash,
		Log:  discardLogger(),
	})
	if err != nil {
		t.Fatalf("verify.New: %v", err)
	}
	if err := f.acceptWith(store, 1, f.entries); err != nil {
		t.Fatalf("accept: %v", err)
	}
	if _, _, _, ok := store.Verified("mock-8b-q4"); ok {
		t.Fatal("an attached model with a missing weights file verified")
	}
	if fetched != 0 {
		t.Errorf(
			"the verifier fetched %d shard(s) on an attached node — attach mode "+
				"never fetches",
			fetched,
		)
	}
}
