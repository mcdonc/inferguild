package catalog_test

import (
	"crypto/ed25519"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mcdonc/inferguild/internal/catalog"
	"github.com/mcdonc/inferguild/protocol"
)

// fixtureDoc is a valid one-model document.
func fixtureDoc(version int) catalog.Document {
	return catalog.Document{
		Version: version,
		Models: []protocol.ModelEntry{{
			ID: "mock-8b-q4", Quant: "q4_0", Context: 8192,
			Price: protocol.Price{InPer1k: 1, OutPer1k: 2},
			// DESIGN's tier anchor: t3 is 16–24GB, ~25–40 tok/s.
			TierMin: "t3",
			Files: []protocol.ModelFile{{
				Name:   "mock-8b-q4.gguf",
				SHA256: strings.Repeat("9f2c", 16),
				Bytes:  1048576,
				URL:    "https://guildhall.example/w/mock-8b-q4.gguf",
			}},
		}},
	}
}

// badSet is one artifact set of the named format carrying one
// well-formed file — the seed the Validate table's mutations bend.
// The url is empty on purpose: an attached set is hashed where it
// lies, never fetched, so a set line owes no transport.
func badSet(format string) []protocol.ArtifactSet {
	return []protocol.ArtifactSet{{
		Format: format,
		Files: []protocol.ModelFile{{
			Name:   "model.safetensors",
			SHA256: strings.Repeat("ab", 32),
			Bytes:  2048,
		}},
	}}
}

// writeTemp parks b in a temp file and returns the path.
func writeTemp(t *testing.T, b []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// TestTierPriceColumn pins the price column (#150): the class's
// price answers from the table — the founder's ladder, byte for
// byte (1/2, 2/4, 3/6, 4/8, 6/12; the out half at twice the in
// half) — so the bless's suggestion and the founder's hand-set
// prices stay commensurable by construction. An unknown class
// prices nothing.
func TestTierPriceColumn(t *testing.T) {
	want := map[string][2]int64{
		"t1": {1, 2},
		"t2": {2, 4},
		"t3": {3, 6},
		"t4": {4, 8},
		"t5": {6, 12},
	}
	for id, io := range want {
		p, ok := catalog.TierPrice(id)
		if !ok {
			t.Fatalf("TierPrice(%s): not a class", id)
		}
		if p.InPer1k != io[0] || p.OutPer1k != io[1] {
			t.Fatalf("TierPrice(%s) = %d:%d, want %d:%d",
				id, p.InPer1k, p.OutPer1k, io[0], io[1])
		}
	}
	if _, ok := catalog.TierPrice("t9"); ok {
		t.Fatal("an unknown class priced itself")
	}
}

// TestSmallestTierFor pins the band walk (#150): the smallest
// class whose ceiling holds the need — boundaries inclusive at
// the ceiling, and the ceilingless top class catches what the
// table cannot bound.
func TestSmallestTierFor(t *testing.T) {
	cases := []struct {
		need int64
		want string
	}{
		{0, "t1"},
		{8192, "t1"},
		{8193, "t2"},
		{16384, "t2"},
		{16385, "t3"},
		{24576, "t3"},
		{24577, "t4"},
		{49152, "t4"},
		{49153, "t5"},
		{1 << 20, "t5"},
	}
	for _, c := range cases {
		if got := catalog.SmallestTierFor(c.need).ID; got != c.want {
			t.Fatalf("SmallestTierFor(%d) = %s, want %s", c.need, got, c.want)
		}
	}

	// The map and the walk stay in sync: a class the table names
	// but the walk cannot reach is a class the suggestion never
	// returns. The ceiling rung proves each class's own band
	// selects it; the top class proves by its floor, its ceiling
	// being none.
	for _, id := range []string{"t1", "t2", "t3", "t4", "t5"} {
		cl, ok := catalog.TierOf(id)
		if !ok {
			t.Fatalf("TierOf(%s): not a class", id)
		}
		need := int64(cl.VRAMMaxMB)
		if cl.VRAMMaxMB == 0 {
			need = int64(cl.VRAMMinMB) + 1
		}
		if got := catalog.SmallestTierFor(need).ID; got != id {
			t.Fatalf("the walk never reaches %s: SmallestTierFor(%d) = %s",
				id, need, got)
		}
	}
}

// TestAttachedContainers pins the identity-level entries (#89): a
// model entry carries the attached containers — a safetensors index
// plus its shards, a .rad container, a second GGUF — url-less,
// one set per format, and the signature covers every set's bytes.
func TestAttachedContainers(t *testing.T) {
	doc := fixtureDoc(1)
	doc.Models[0].Artifacts = []protocol.ArtifactSet{
		{
			Format: "safetensors",
			Files: []protocol.ModelFile{
				{
					Name:   "model.safetensors.index.json",
					SHA256: strings.Repeat("11", 32),
					Bytes:  1024,
				},
				{
					Name:   "model-00001-of-00002.safetensors",
					SHA256: strings.Repeat("22", 32),
					Bytes:  4 << 30,
				},
				{
					Name:   "model-00002-of-00002.safetensors",
					SHA256: strings.Repeat("33", 32),
					Bytes:  3 << 30,
				},
			},
		},
		{Format: "rad", Files: []protocol.ModelFile{
			{
				Name:   "mock-8b-q4.rad",
				SHA256: strings.Repeat("44", 32),
				Bytes:  5 << 30,
			},
		}},
		{Format: "gguf", Files: []protocol.ModelFile{
			{
				Name:   "mock-8b-q4-q8.gguf",
				SHA256: strings.Repeat("55", 32),
				Bytes:  9 << 30,
			},
		}},
	}
	if err := catalog.Validate(doc); err != nil {
		t.Fatalf("the identity-level entry does not validate: %v", err)
	}

	// The round trip: what the guildhall signs, a node verifies —
	// every container's hashes travel inside the signature.
	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	s, err := catalog.Sign(doc, priv)
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	der, err := x509.MarshalPKIXPublicKey(priv.Public().(ed25519.PublicKey))
	if err != nil {
		t.Fatal(err)
	}
	pub, err := catalog.LoadPublicKey(
		writeTemp(
			t,
			pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}),
		),
	)
	if err != nil {
		t.Fatal(err)
	}
	if s.Catalog.Models[0].ID != "mock-8b-q4" ||
		len(s.Catalog.Models[0].Artifacts) != 3 {
		t.Fatalf(
			"the signed catalog lost the attached containers: %+v",
			s.Catalog.Models[0],
		)
	}
	tampered := s.Catalog.Models[0].Artifacts[1].Files[0].SHA256
	s.Catalog.Models[0].Artifacts[1].Files[0].SHA256 = strings.Repeat("ff", 32)
	if err := catalog.Verify(s, pub); err == nil {
		t.Fatal(
			"a tampered .rad hash verified — the signature does not cover the " +
				"attached containers",
		)
	}
	s.Catalog.Models[0].Artifacts[1].Files[0].SHA256 = tampered
	if err := catalog.Verify(s, pub); err != nil {
		t.Fatalf("the untampered catalog does not verify: %v", err)
	}
}

// genKey mints an in-memory key pair.
func genKey(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	return pub, priv
}

// signFixture signs fixtureDoc's shape at version.
func signFixture(
	t *testing.T,
	version int,
	key ed25519.PrivateKey,
) catalog.Signed {
	t.Helper()
	s, err := catalog.Sign(fixtureDoc(version), key)
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	return s
}

// TestSignVerifyRoundTrip pins the acceptance round trip: a
// document signed with the guild key verifies against the public
// key — signature prefixed, version and body intact.
func TestSignVerifyRoundTrip(t *testing.T) {
	pub, priv := genKey(t)
	s := signFixture(t, 14, priv)
	if s.Version != 14 {
		t.Fatalf("signed version = %d, want 14", s.Version)
	}
	if !strings.HasPrefix(s.Signature, catalog.SigPrefix) {
		t.Fatalf(
			"signature %q is not %s-prefixed (§4's wire shape)",
			s.Signature,
			catalog.SigPrefix,
		)
	}
	if len(s.Catalog.Models) != 1 || s.Catalog.Models[0].ID != "mock-8b-q4" {
		t.Fatalf("signed catalog = %+v", s.Catalog.Models)
	}
	if err := catalog.Verify(s, pub); err != nil {
		t.Fatalf("verify: %v", err)
	}
}

// TestTamperedCatalogFails pins the other acceptance half: a
// tampered body, a moved version, an unsigned catalog, a malformed
// signature, and the wrong key all fail verification.
func TestTamperedCatalogFails(t *testing.T) {
	pub, priv := genKey(t)
	s := signFixture(t, 14, priv)

	// A tampered price.
	tamperedPrice := s
	tamperedPrice.Catalog.Models[0].Price.OutPer1k = 99
	if err := catalog.Verify(tamperedPrice, pub); err == nil {
		t.Fatal(
			"a tampered price verified — the signature covers the body's bytes",
		)
	}

	// A tampered file hash.
	tamperedHash := s
	tamperedHash.Catalog.Models[0].Files[0].SHA256 = strings.Repeat("ab12", 16)
	if err := catalog.Verify(tamperedHash, pub); err == nil {
		t.Fatal("a tampered file hash verified")
	}

	// A moved version: same bytes relabeled.
	moved := s
	moved.Version = 15
	if err := catalog.Verify(moved, pub); err == nil {
		t.Fatal("a version relabel verified — the signature covers the version")
	}

	// Unsigned.
	unsigned := s
	unsigned.Signature = ""
	if err := catalog.Verify(unsigned, pub); err == nil {
		t.Fatal("an unsigned catalog verified")
	}

	// Malformed signatures.
	for _, bad := range []string{
		"not-a-sig",
		catalog.SigPrefix + "!!!",
		catalog.SigPrefix + "AAAA",
	} {
		malformed := s
		malformed.Signature = bad
		if err := catalog.Verify(malformed, pub); err == nil {
			t.Fatalf("malformed signature %q verified", bad)
		}
	}

	// The wrong key.
	otherPub, _ := genKey(t)
	if err := catalog.Verify(s, otherPub); err == nil {
		t.Fatal("a signature verified against a key that did not sign it")
	}
}

// TestSignRejectsInvalidDocuments pins sign's input gate: a
// document Validate refuses is never signed, so nothing unverified
// reaches the wire through this path.
func TestSignRejectsInvalidDocuments(t *testing.T) {
	_, priv := genKey(t)
	bad := fixtureDoc(1)
	bad.Models[0].TierMin = "t9"
	if _, err := catalog.Sign(bad, priv); err == nil {
		t.Fatal("a document with an unknown tier was signed")
	}
	// A key of the wrong size is refused too, not panic-level
	// trust in the caller.
	if _, err := catalog.Sign(
		fixtureDoc(1),
		ed25519.PrivateKey(make([]byte, 8)),
	); err == nil {
		t.Fatal("a non-ed25519 key signed a catalog")
	}
}

// TestValidate pins the curation invariants: every field the
// manifest's contracts hang on, each failing loudly by name.
func TestValidate(t *testing.T) {
	cases := []struct {
		name string
		mut  func(*catalog.Document)
		want string
	}{
		{
			"version 0",
			func(d *catalog.Document) { d.Version = 0 },
			"versioned from 1",
		},
		{"duplicate id", func(d *catalog.Document) {
			d.Models = append(d.Models, d.Models[0])
		}, "appears twice"},
		{
			"empty id",
			func(d *catalog.Document) { d.Models[0].ID = "" },
			"empty id",
		},
		{
			"empty quant",
			func(d *catalog.Document) { d.Models[0].Quant = "" },
			"empty quant",
		},
		{
			"zero context",
			func(d *catalog.Document) { d.Models[0].Context = 0 },
			"context",
		},
		{
			"negative in price",
			func(d *catalog.Document) { d.Models[0].Price.InPer1k = -1 },
			"negative price",
		},
		{
			"unknown tier",
			func(d *catalog.Document) { d.Models[0].TierMin = "t6" },
			"performance class",
		},
		{
			"no files",
			func(d *catalog.Document) { d.Models[0].Files = nil },
			"no files",
		},
		{
			"unknown assurance_min",
			func(d *catalog.Document) { d.Models[0].AssuranceMin = "cash-backed" },
			"not one of the ladder",
		},
		{
			"empty file name",
			func(d *catalog.Document) { d.Models[0].Files[0].Name = "" },
			"empty file name",
		},
		{
			"short file hash",
			func(d *catalog.Document) { d.Models[0].Files[0].SHA256 = "9f2c" },
			"64 hex",
		},
		{
			"non-hex file hash",
			func(d *catalog.Document) {
				d.Models[0].Files[0].SHA256 = strings.Repeat("zz", 32)
			},
			"64 hex",
		},
		{
			"zero file bytes",
			func(d *catalog.Document) { d.Models[0].Files[0].Bytes = 0 },
			"a size",
		},
		{
			"empty file url",
			func(d *catalog.Document) { d.Models[0].Files[0].URL = "" },
			"no url",
		},
		{"unknown artifact format", func(d *catalog.Document) {
			d.Models[0].Artifacts = badSet("onnx")
		}, "gguf, rad, safetensors, exl2, exl3, and nvfp4"},
		{"duplicate artifact format", func(d *catalog.Document) {
			d.Models[0].Artifacts = append(badSet("gguf"), badSet("gguf")...)
		}, "two gguf artifact sets"},
		{"gguf set with two files", func(d *catalog.Document) {
			s := badSet("gguf")
			s[0].Files = append(s[0].Files, s[0].Files[0])
			d.Models[0].Artifacts = s
		}, "a container is one file"},
		{"rad set with two files", func(d *catalog.Document) {
			s := badSet("rad")
			s[0].Files = append(s[0].Files, s[0].Files[0])
			d.Models[0].Artifacts = s
		}, "a container is one file"},
		{"empty safetensors set", func(d *catalog.Document) {
			s := badSet("safetensors")
			s[0].Files = nil
			d.Models[0].Artifacts = s
		}, "no files in its safetensors set"},
		{"empty exl3 set", func(d *catalog.Document) {
			s := badSet("exl3")
			s[0].Files = nil
			d.Models[0].Artifacts = s
		}, "no files in its exl3 set"},
		{"nvfp4 set without the marker", func(d *catalog.Document) {
			s := badSet("nvfp4")
			s[0].Files[0].Name = "model.safetensors"
			d.Models[0].Artifacts = s
		}, "the quant config is part of the set"},
		{"exl3 set without the marker", func(d *catalog.Document) {
			s := badSet("exl3")
			s[0].Files[0].Name = "model.safetensors"
			d.Models[0].Artifacts = s
		}, "the quant config is part of the set"},
		{"nvfp4 set with the marker and no shards", func(d *catalog.Document) {
			s := badSet("nvfp4")
			s[0].Files[0].Name = "hf_quant_config.json"
			d.Models[0].Artifacts = s
		}, "no safetensors shard"},
		{"artifact file empty name", func(d *catalog.Document) {
			s := badSet("safetensors")
			s[0].Files[0].Name = ""
			d.Models[0].Artifacts = s
		}, "empty file name"},
		{"file name with separator", func(d *catalog.Document) {
			d.Models[0].Files[0].Name = "../escape.gguf"
			d.Models[0].Files[0].SHA256 = strings.Repeat("9f2c", 16)
		}, "path or record separator"},
		{"artifact file short hash", func(d *catalog.Document) {
			s := badSet("safetensors")
			s[0].Files[0].SHA256 = "9f2c"
			d.Models[0].Artifacts = s
		}, "64 hex"},
		{"artifact file zero bytes", func(d *catalog.Document) {
			s := badSet("safetensors")
			s[0].Files[0].Bytes = 0
			d.Models[0].Artifacts = s
		}, "a size"},
	}
	for _, c := range cases {
		d := fixtureDoc(1)
		c.mut(&d)
		err := catalog.Validate(d)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want one naming %q", c.name, err, c.want)
		}
	}
	// The fixture itself validates, and an empty model list is a
	// valid catalog — a guild with nothing approved yet.
	if err := catalog.Validate(fixtureDoc(1)); err != nil {
		t.Fatalf("fixture does not validate: %v", err)
	}
	if err := catalog.Validate(catalog.Document{Version: 1}); err != nil {
		t.Fatalf("an empty catalog does not validate: %v", err)
	}
	// The snapshot quant formats (#143) validate as multi-file sets;
	// the marker-quant ones must carry their quant config.
	for _, tc := range []struct{ format, marker string }{
		{"exl2", ""},
		{"exl3", protocol.MarkerEXL3},
		{"nvfp4", protocol.MarkerNVFP4},
	} {
		d := fixtureDoc(1)
		s := badSet(tc.format)
		s[0].Files[0].Name = "model.safetensors"
		if tc.marker != "" {
			s[0].Files = append(s[0].Files, protocol.ModelFile{
				Name:   tc.marker,
				SHA256: strings.Repeat("cd", 32),
				Bytes:  512,
			})
		} else {
			s[0].Files = append(s[0].Files, protocol.ModelFile{
				Name:   "model-00001-of-00002.safetensors",
				SHA256: strings.Repeat("ef", 32),
				Bytes:  2048,
			})
		}
		d.Models[0].Artifacts = s
		if err := catalog.Validate(d); err != nil {
			t.Fatalf("%s: a multi-file set does not validate: %v", tc.format, err)
		}
	}
}

// TestValidateAcceptsAssuranceMin pins the entry minimum's
// acceptance half (#118): every ladder rung word is a valid
// requirement, and the unset field stays valid — an entry without
// one routes at the policy floor as before.
func TestValidateAcceptsAssuranceMin(t *testing.T) {
	for _, rung := range []string{
		"",
		protocol.AssuranceDeclared,
		protocol.AssuranceChallengeVerified,
		protocol.AssuranceHashVerified,
	} {
		d := fixtureDoc(1)
		d.Models[0].AssuranceMin = rung
		if err := catalog.Validate(d); err != nil {
			t.Fatalf("assurance_min %q refused: %v", rung, err)
		}
	}
}

// TestValidateReasoningMin pins the reasoning budget hint's shape
// (#114): zero (absent) and a hint inside the context are valid; a
// negative count and a hint at or above the entry's own context
// are curation typos, refused at load.
func TestValidateReasoningMin(t *testing.T) {
	for _, hint := range []int{0, 1, 8191} {
		d := fixtureDoc(1)
		d.Models[0].ReasoningMinTokens = hint
		if err := catalog.Validate(d); err != nil {
			t.Fatalf("reasoning_min_tokens %d refused: %v", hint, err)
		}
	}
	for _, tc := range []struct {
		name string
		hint int
	}{
		{"negative", -1},
		{"at the context", 8192},
		{"above the context", 9000},
	} {
		d := fixtureDoc(1)
		d.Models[0].ReasoningMinTokens = tc.hint
		err := catalog.Validate(d)
		if err == nil || !strings.Contains(err.Error(), "reasoning_min_tokens") {
			t.Fatalf(
				"%s hint %d: err %v, want a reasoning_min_tokens refusal",
				tc.name,
				tc.hint,
				err,
			)
		}
	}
}

// TestLoad reads a real file: the good fixture parses, and a
// malformed or invalid one fails with the path in the error.
func TestLoad(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "catalog.json")
	b, err := json.Marshal(fixtureDoc(3))
	if err != nil {
		t.Fatalf("marshal fixture: %v", err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatalf("write catalog: %v", err)
	}
	d, err := catalog.Load(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if d.Version != 3 || len(d.Models) != 1 {
		t.Fatalf("loaded = %+v", d)
	}

	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatalf("write broken catalog: %v", err)
	}
	if _, err := catalog.Load(path); err == nil ||
		!strings.Contains(err.Error(), path) {
		t.Fatalf("broken file: err = %v, want one naming %s", err, path)
	}

	if _, err := catalog.Load(filepath.Join(dir, "missing.json")); err == nil {
		t.Fatal("a missing file loaded")
	}
}

// TestKeyFileDiscipline pins the key's 0600 discipline: a key file
// the group or the world can read is refused, and an owner-only
// one loads.
func TestKeyFileDiscipline(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "key.pem")
	_, priv := genKey(t)
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})

	if err := os.WriteFile(path, pemBytes, 0o644); err != nil {
		t.Fatalf("write loose key: %v", err)
	}
	if _, err := catalog.LoadPrivateKey(path); err == nil {
		t.Fatal(
			"a group-readable key loaded — a bearer-grade secret is owner-only",
		)
	}

	// WriteFile does not chmod an existing file, so the tight key
	// goes to a fresh path.
	path = filepath.Join(dir, "key-tight.pem")
	if err := os.WriteFile(path, pemBytes, 0o600); err != nil {
		t.Fatalf("write tight key: %v", err)
	}
	if k, err := catalog.LoadPrivateKey(path); err != nil ||
		len(k) != ed25519.PrivateKeySize {
		t.Fatalf("owner-only key: %v, len %d", err, len(k))
	}
}

// TestKeyFileFormat pins what LoadPrivateKey accepts: PKCS#8 PEM
// ed25519 only — an RSA key or a non-PEM file is refused with the
// path in the error.
func TestKeyFileFormat(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "key.pem")

	if err := os.WriteFile(path, []byte("not a pem"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := catalog.LoadPrivateKey(path); err == nil ||
		!strings.Contains(err.Error(), path) {
		t.Fatalf("non-PEM: err = %v, want one naming %s", err, path)
	}
}

// TestGenerateKey pins the keygen's contract: a fresh key at the
// path (owner-only, PKCS#8 PEM), the public half returned as PEM,
// and an existing path refused — rotation is deliberate, never an
// accident of re-running the command.
func TestGenerateKey(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "key.pem")

	pubPEM, err := catalog.GenerateKey(path)
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if st.Mode().Perm()&0o077 != 0 {
		t.Fatalf(
			"generated key is mode %04o — a bearer-grade secret is owner-only",
			st.Mode().Perm(),
		)
	}

	// The private half loads, and signs something the public half
	// verifies: the pair GenerateKey returned is a working pair.
	priv, err := catalog.LoadPrivateKey(path)
	if err != nil {
		t.Fatalf("load generated key: %v", err)
	}
	s := signFixture(t, 1, priv)
	blk, _ := pem.Decode(pubPEM)
	if blk == nil {
		t.Fatalf("public half is not PEM: %q", pubPEM)
	}
	pub, err := x509.ParsePKIXPublicKey(blk.Bytes)
	if err != nil {
		t.Fatalf("parse public half: %v", err)
	}
	ed, ok := pub.(ed25519.PublicKey)
	if !ok {
		t.Fatalf("public half is %T, want ed25519", pub)
	}
	if err := catalog.Verify(s, ed); err != nil {
		t.Fatalf("generated pair does not sign and verify: %v", err)
	}

	// A second run refuses to clobber the trust root.
	if _, err := catalog.GenerateKey(path); err == nil {
		t.Fatal(
			"keygen overwrote an existing key — the guild key is the trust root",
		)
	}
}

// challengeFixture builds a well-formed two-probe set for the
// signature tests. The first probe's message decodes from JSON with
// an unknown field and an escape-bearing string — the
// canonicalization's unknown-field preservation is part of the
// signing contract (signedChallengeDoc's comment), and the fixture
// holds it to the round trip.
func challengeFixture() *protocol.ChallengeDispatch {
	zero := 0.0
	var templated protocol.ChatMessage
	if err := json.Unmarshal(
		[]byte(`{"role":"user","content":"profile <prompt> & more",`+
			`"x_template":"guild-v1"}`),
		&templated); err != nil {
		panic(err)
	}
	return &protocol.ChallengeDispatch{
		Challenge: "ch_01H",
		Model:     "qwen3-14b-q4",
		Probes: []protocol.ChallengeProbe{
			{
				ID: "p1", Kind: protocol.ChallengeLogprob,
				Messages:  []protocol.ChatMessage{templated},
				MaxTokens: 16, Temperature: &zero, TopLogprobs: 3,
			},
			{
				ID: "p2", Kind: protocol.ChallengeCanary,
				Messages: []protocol.ChatMessage{
					{Role: "user", Content: json.RawMessage(`"canary prompt"`)},
				},
				MaxTokens: 8,
			},
		},
	}
}

// signChallenge signs the fixture set and stores the signature on
// it, the guildhall's rotation-time shape.
func signChallenge(
	t *testing.T,
	d *protocol.ChallengeDispatch,
	key ed25519.PrivateKey,
) {
	t.Helper()
	sig, err := catalog.SignChallenge(d, key)
	if err != nil {
		t.Fatalf("sign challenge: %v", err)
	}
	d.Signature = sig
}

// TestChallengeSignVerifyRoundTrip pins the dispatch round trip:
// a set signed at rotation verifies at the beadle, across a wire
// round trip — the guildhall signs its Go value, the beadle
// re-canonicalizes what the JSON decode handed it, and the two
// must agree byte for byte.
func TestChallengeSignVerifyRoundTrip(t *testing.T) {
	pub, priv := genKey(t)
	d := challengeFixture()
	signChallenge(t, d, priv)

	// The wire hop: encode, decode, verify the decoded copy.
	b, err := json.Marshal(d)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var got protocol.ChallengeDispatch
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if err := catalog.VerifyChallenge(&got, pub); err != nil {
		t.Fatalf("verify across the wire: %v", err)
	}
	if err := catalog.VerifyChallenge(d, pub); err != nil {
		t.Fatalf("verify in memory: %v", err)
	}
}

// TestChallengeSignatureFailures pins the refusal half: a tampered
// probe, a re-labeled set, an unsigned dispatch, and a foreign key
// all fail — the beadle answers nothing it cannot attribute.
func TestChallengeSignatureFailures(t *testing.T) {
	pub, priv := genKey(t)
	d := challengeFixture()
	signChallenge(t, d, priv)

	// A swapped prompt: the capture would vouch for a different one.
	swapped := *d
	swapped.Probes = append([]protocol.ChallengeProbe(nil), d.Probes...)
	swapped.Probes[1].Messages = []protocol.ChatMessage{
		{Role: "user", Content: json.RawMessage(`"different prompt"`)},
	}
	if err := catalog.VerifyChallenge(&swapped, pub); err == nil {
		t.Fatal("a swapped prompt verified — the signature covers the probes")
	}

	// A re-labeled set: same probes, different rotation identity.
	relabeled := *d
	relabeled.Challenge = "ch_other"
	if err := catalog.VerifyChallenge(&relabeled, pub); err == nil {
		t.Fatal("a re-labeled set verified — the signature covers the set id")
	}

	// Unsigned.
	unsigned := *d
	unsigned.Signature = ""
	if err := catalog.VerifyChallenge(&unsigned, pub); err == nil {
		t.Fatal("an unsigned dispatch verified")
	}

	// The wrong key.
	otherPub, _ := genKey(t)
	if err := catalog.VerifyChallenge(d, otherPub); err == nil {
		t.Fatal("a signature verified against a key that did not sign it")
	}
}

// TestSignChallengeRejectsBadSets pins the signer's input gate: a
// set Validate refuses is never signed, so the guildhall cannot
// bless a dispatch the beadle would refuse unread.
func TestSignChallengeRejectsBadSets(t *testing.T) {
	_, priv := genKey(t)
	d := challengeFixture()
	d.Probes[0].Kind = "attention"
	if _, err := catalog.SignChallenge(d, priv); err == nil {
		t.Fatal(
			"a bad set signed — the signature must never bless a dispatch the " +
				"beadle refuses",
		)
	}
}
