package catalog_test

import (
	"bytes"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mcdonc/inferguild/internal/catalog"
	"github.com/mcdonc/inferguild/protocol"
)

func fixtureDoc(version int) catalog.Document {
	// The entry carries no bytes (#536): the declared facts are the
	// whole manifest. Files and Artifacts stay nil — the fields
	// remain on the wire struct so the canonical domain does not
	// move, and a file that populates them is stripped at load with
	// a warning (#563).
	return catalog.Document{
		Version: version,
		Models: []protocol.ModelEntry{{
			ID: "mock-8b-q4", Quant: "q4_0", Context: 8192,
			Price: protocol.Price{InPer1k: 1, OutPer1k: 2},

			TierMin: "t3",
		}},
	}
}

// legacyFiles is the pre-collapse manifest shape: the file set an
// old hall's catalog carried. It stays constructible on the wire
// struct (the canonical domain must not move), and the new Validate
// and Verify both refuse it — the migration's loud hand.
func legacyFiles() []protocol.ModelFile {
	return []protocol.ModelFile{{
		Name:   "mock-8b-q4.gguf",
		SHA256: strings.Repeat("9f2c", 16),
		Bytes:  1048576,
		URL:    "https://guildhall.example/w/mock-8b-q4.gguf",
	}}
}

func writeTemp(t *testing.T, b []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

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

// TestFileslessCanonicalBytes pins the canonical-domain rule
// (#536, #541): the new hall's signed body carries "files":null —
// exactly what an old-struct daemon re-marshals for a files-less
// entry — so the signature verifies on the old daemon and it
// delists its own container-lane models instead of refusing the
// whole catalog. The refusal is the daemon's own verify pass, not
// a moved byte here.
func TestFileslessCanonicalBytes(t *testing.T) {
	_, priv := genKey(t)
	// The entry carries the optional fields the old struct kept —
	// the challenge rate, the output cap, the reasoning flag, the
	// ceiling — so the byte-equality pin covers the whole tail,
	// not a bare entry.
	doc := fixtureDoc(14)
	doc.Models[0].Rates = &protocol.EntryRates{
		Challenge: &protocol.Price{InPer1k: 9, OutPer1k: 18},
	}
	doc.Models[0].MaxOutputTokens = 4096
	doc.Models[0].Reasoning = true
	doc.Models[0].TokSCeiling = 60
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

	// The old struct: the fields the new one dropped (assurance_min,
	// rates.hash) beside every field it kept, in the old declaration
	// order. A files-less entry re-marshals through it to the same
	// bytes the new hall signed.
	type oldEntry struct {
		ID        string                 `json:"id"`
		Quant     string                 `json:"quant"`
		Context   int                    `json:"context"`
		Price     protocol.Price         `json:"price"`
		TierMin   string                 `json:"tier_min"`
		Files     []protocol.ModelFile   `json:"files"`
		Artifacts []protocol.ArtifactSet `json:"artifacts,omitempty"`
		Rates     *struct {
			Challenge *protocol.Price `json:"challenge,omitempty"`
			Hash      *protocol.Price `json:"hash,omitempty"`
		} `json:"rates,omitempty"`
		Challenge *struct {
			References []struct {
				Probe    string    `json:"probe"`
				Canary   string    `json:"canary,omitempty"`
				Logprobs []float64 `json:"logprobs,omitempty"`
			} `json:"references"`
		} `json:"challenge,omitempty"`
		AssuranceMin    string  `json:"assurance_min,omitempty"`
		MaxOutputTokens int     `json:"max_output_tokens,omitempty"`
		Reasoning       bool    `json:"reasoning,omitempty"`
		TokSCeiling     float64 `json:"tok_s_ceiling,omitempty"`
	}
	type oldCatalog struct {
		Models []oldEntry `json:"models"`
	}
	type oldDoc struct {
		CatalogVersion int        `json:"catalog_version"`
		Catalog        oldCatalog `json:"catalog"`
	}
	b, err := json.Marshal(s.Catalog.Models[0])
	if err != nil {
		t.Fatal(err)
	}
	var oe oldEntry
	if err := json.Unmarshal(b, &oe); err != nil {
		t.Fatal(err)
	}
	oldBytes, err := json.Marshal(oldDoc{CatalogVersion: 14, Catalog: oldCatalog{
		Models: []oldEntry{oe},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(oldBytes), `"files":null`) {
		t.Fatalf(
			"the old struct re-marshals files some other way: %s",
			oldBytes,
		)
	}
	for _, key := range []string{
		`"rates":{"challenge":`,
		`"max_output_tokens":4096`,
		`"reasoning":true`,
		`"tok_s_ceiling":60`,
	} {
		if !strings.Contains(string(oldBytes), key) {
			t.Fatalf(
				"the old struct dropped %q the new body carries: %s",
				key, oldBytes,
			)
		}
	}
	// The re-marshal of the new body is byte-identical to the new
	// canonical form, so an old daemon's signature check passes.
	newBytes, err := json.Marshal(struct {
		CatalogVersion int              `json:"catalog_version"`
		Catalog        protocol.Catalog `json:"catalog"`
	}{CatalogVersion: 14, Catalog: s.Catalog})
	if err != nil {
		t.Fatal(err)
	}
	if string(oldBytes) != string(newBytes) {
		t.Fatalf(
			"canonical bytes moved under the old struct:\nold: %s\nnew: %s",
			oldBytes,
			newBytes,
		)
	}
	if err := catalog.Verify(s, pub); err != nil {
		t.Fatalf("the new body does not verify: %v", err)
	}
}

// TestVerifyRefusesOldShapeCatalog pins the transition window
// (#536): a manifest-carrying catalog — an old hall's body — is
// refused whole by the new Verify, whatever its signature says.
// The window closes when the hall upgrades and re-signs.
func TestVerifyRefusesOldShapeCatalog(t *testing.T) {
	pub, priv := genKey(t)
	doc := fixtureDoc(14)
	doc.Models[0].Files = legacyFiles()

	// Sign refuses the document now (Validate names the strip), so
	// the old hall's signature is minted by hand over the same
	// canonical bytes the old code produced.
	cat := protocol.Catalog{Models: doc.Models}
	b, err := json.Marshal(struct {
		CatalogVersion int              `json:"catalog_version"`
		Catalog        protocol.Catalog `json:"catalog"`
	}{CatalogVersion: 14, Catalog: cat})
	if err != nil {
		t.Fatal(err)
	}
	s := catalog.Signed{
		Version: 14,
		Catalog: cat,
		Signature: catalog.SigPrefix + base64.StdEncoding.EncodeToString(
			ed25519.Sign(priv, b),
		),
	}
	if err := catalog.Verify(s, pub); err == nil ||
		!strings.Contains(err.Error(), "strip the files block") {
		t.Fatalf(
			"an old-shape catalog verified: %v, want the strip-named refusal",
			err,
		)
	}

	// The artifacts shape refuses the same way.
	doc.Models[0].Files = nil
	doc.Models[0].Artifacts = []protocol.ArtifactSet{{
		Format: "gguf", Files: legacyFiles(),
	}}
	cat = protocol.Catalog{Models: doc.Models}
	b, err = json.Marshal(struct {
		CatalogVersion int              `json:"catalog_version"`
		Catalog        protocol.Catalog `json:"catalog"`
	}{CatalogVersion: 14, Catalog: cat})
	if err != nil {
		t.Fatal(err)
	}
	s = catalog.Signed{
		Version: 14,
		Catalog: cat,
		Signature: catalog.SigPrefix + base64.StdEncoding.EncodeToString(
			ed25519.Sign(priv, b),
		),
	}
	if err := catalog.Verify(s, pub); err == nil ||
		!strings.Contains(err.Error(), "strip the artifacts block") {
		t.Fatalf(
			"an old-shape artifact catalog verified: %v, want the strip-named "+
				"refusal",
			err,
		)
	}
}

func genKey(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	return pub, priv
}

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

func TestTamperedCatalogFails(t *testing.T) {
	pub, priv := genKey(t)
	s := signFixture(t, 14, priv)

	tamperedPrice := s
	tamperedPrice.Catalog.Models[0].Price.OutPer1k = 99
	if err := catalog.Verify(tamperedPrice, pub); err == nil {
		t.Fatal(
			"a tampered price verified — the signature covers the body's bytes",
		)
	}

	tamperedTier := s
	tamperedTier.Catalog.Models[0].TierMin = "t5"
	if err := catalog.Verify(tamperedTier, pub); err == nil {
		t.Fatal("a tampered tier verified")
	}

	moved := s
	moved.Version = 15
	if err := catalog.Verify(moved, pub); err == nil {
		t.Fatal("a version relabel verified — the signature covers the version")
	}

	unsigned := s
	unsigned.Signature = ""
	if err := catalog.Verify(unsigned, pub); err == nil {
		t.Fatal("an unsigned catalog verified")
	}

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

	otherPub, _ := genKey(t)
	if err := catalog.Verify(s, otherPub); err == nil {
		t.Fatal("a signature verified against a key that did not sign it")
	}
}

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
			"negative tok_s_ceiling",
			func(d *catalog.Document) { d.Models[0].TokSCeiling = -1 },
			"tok_s_ceiling",
		},
		{
			"files still populated",
			func(d *catalog.Document) { d.Models[0].Files = legacyFiles() },
			"strip the files block",
		},
		{
			"artifacts still populated",
			func(d *catalog.Document) {
				d.Models[0].Artifacts = []protocol.ArtifactSet{{
					Format: "gguf", Files: legacyFiles(),
				}}
			},
			"strip the artifacts block",
		},
		{
			"negative challenge rate",
			func(d *catalog.Document) {
				d.Models[0].Rates = &protocol.EntryRates{
					Challenge: &protocol.Price{InPer1k: 1, OutPer1k: -3},
				}
			},
			"negative challenge rate",
		},
	}
	for _, c := range cases {
		d := fixtureDoc(1)
		c.mut(&d)
		err := catalog.Validate(d)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want one naming %q", c.name, err, c.want)
		}
	}

	if err := catalog.Validate(fixtureDoc(1)); err != nil {
		t.Fatalf("fixture does not validate: %v", err)
	}
	if err := catalog.Validate(catalog.Document{Version: 1}); err != nil {
		t.Fatalf("an empty catalog does not validate: %v", err)
	}
}

// TestValidateMaxOutput pins the output cap's shape (#236): zero
// (absent) and a cap inside the context are valid; a negative
// count and a cap at or above the entry's own context are
// curation typos, refused at load.
func TestValidateMaxOutput(t *testing.T) {
	for _, cap := range []int{0, 1, 8191} {
		d := fixtureDoc(1)
		d.Models[0].MaxOutputTokens = cap
		if err := catalog.Validate(d); err != nil {
			t.Fatalf("max_output_tokens %d refused: %v", cap, err)
		}
	}
	for _, tc := range []struct {
		name string
		cap  int
	}{
		{"negative", -1},
		{"at the context", 8192},
		{"above the context", 9000},
	} {
		d := fixtureDoc(1)
		d.Models[0].MaxOutputTokens = tc.cap
		err := catalog.Validate(d)
		if err == nil || !strings.Contains(err.Error(), "max_output_tokens") {
			t.Fatalf(
				"%s cap %d: err %v, want a max_output_tokens refusal",
				tc.name,
				tc.cap,
				err,
			)
		}
	}
}

// TestValidateTokSCeiling pins the plausibility ceiling's shape
// (#390): zero (absent) defers to the tier band and a positive
// ceiling replaces it — both valid. A negative ceiling is a
// curation typo refused at load, and a ceiling below the tier's
// floor is refused too: admission (#62) pins nodes at or above
// the floor, so a sub-floor ceiling flags every job that runs
// above it.
func TestValidateTokSCeiling(t *testing.T) {
	// 25 is t3's floor: the boundary the guard's strict < permits,
	// pinned so a regression to <= cannot refuse the at-floor
	// ceiling silently.
	for _, ceiling := range []float64{0, 25, 60, 250} {
		d := fixtureDoc(1)
		d.Models[0].TokSCeiling = ceiling
		if err := catalog.Validate(d); err != nil {
			t.Fatalf("tok_s_ceiling %v refused: %v", ceiling, err)
		}
	}
	for _, tc := range []struct {
		name    string
		ceiling float64
	}{
		{"negative", -1},
		{"below the tier floor", 24},
	} {
		d := fixtureDoc(1)
		d.Models[0].TokSCeiling = tc.ceiling
		err := catalog.Validate(d)
		if err == nil || !strings.Contains(err.Error(), "tok_s_ceiling") {
			t.Fatalf(
				"%s ceiling %v: err %v, want a tok_s_ceiling refusal",
				tc.name,
				tc.ceiling,
				err,
			)
		}
	}
}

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
	d, err := catalog.Load(path, nil)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if d.Version != 3 || len(d.Models) != 1 {
		t.Fatalf("loaded = %+v", d)
	}

	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatalf("write broken catalog: %v", err)
	}
	if _, err := catalog.Load(path, nil); err == nil ||
		!strings.Contains(err.Error(), path) {
		t.Fatalf("broken file: err = %v, want one naming %s", err, path)
	}

	missing := filepath.Join(dir, "missing.json")
	if _, err := catalog.Load(missing, nil); err == nil {
		t.Fatal("a missing file loaded")
	}
}

// TestLoadStripsRetiredBlocks pins the load-time migration (#563):
// a state file that still carries the retired blocks loads, the
// blocks are stripped, and one warning per block names the strip.
// The strict half is untouched — Validate and Verify still refuse a
// populated block whole (TestValidateRefusesBytes in the catalog
// package, TestVerifyRefusesOldShapeCatalog here).
func TestLoadStripsRetiredBlocks(t *testing.T) {
	d := fixtureDoc(1)
	d.Models[0].Files = legacyFiles()
	d.Models[0].Artifacts = []protocol.ArtifactSet{{
		Format: "gguf", Files: legacyFiles(),
	}}
	b, err := json.Marshal(d)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	path := writeTemp(t, b)

	var logBuf bytes.Buffer
	loaded, err := catalog.Load(
		path, slog.New(slog.NewTextHandler(&logBuf, nil)),
	)
	if err != nil {
		t.Fatalf("load refused the old-shape file: %v", err)
	}
	if len(loaded.Models[0].Files) != 0 ||
		len(loaded.Models[0].Artifacts) != 0 {
		t.Fatalf(
			"the retired blocks survived the load: %+v", loaded.Models[0],
		)
	}
	line := logBuf.String()
	for _, want := range []string{
		"mock-8b-q4", "strip the files block", "strip the artifacts block",
	} {
		if !strings.Contains(line, want) {
			t.Fatalf("the warning log lacks %q:\n%s", want, line)
		}
	}

	// A clean file warns nothing: the warning names the affected
	// entry, and a byte-free entry is not affected.
	clean, err := json.Marshal(fixtureDoc(1))
	if err != nil {
		t.Fatalf("marshal clean: %v", err)
	}
	var quiet bytes.Buffer
	if _, err := catalog.Load(
		writeTemp(t, clean), slog.New(slog.NewTextHandler(&quiet, nil)),
	); err != nil {
		t.Fatalf("load clean: %v", err)
	}
	if quiet.Len() != 0 {
		t.Fatalf("a clean file warned:\n%s", quiet.String())
	}
}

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

	if _, err := catalog.GenerateKey(path); err == nil {
		t.Fatal(
			"keygen overwrote an existing key — the guild key is the trust root",
		)
	}
}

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

func TestChallengeSignVerifyRoundTrip(t *testing.T) {
	pub, priv := genKey(t)
	d := challengeFixture()
	signChallenge(t, d, priv)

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

func TestChallengeSignatureFailures(t *testing.T) {
	pub, priv := genKey(t)
	d := challengeFixture()
	signChallenge(t, d, priv)

	swapped := *d
	swapped.Probes = append([]protocol.ChallengeProbe(nil), d.Probes...)
	swapped.Probes[1].Messages = []protocol.ChatMessage{
		{Role: "user", Content: json.RawMessage(`"different prompt"`)},
	}
	if err := catalog.VerifyChallenge(&swapped, pub); err == nil {
		t.Fatal("a swapped prompt verified — the signature covers the probes")
	}

	relabeled := *d
	relabeled.Challenge = "ch_other"
	if err := catalog.VerifyChallenge(&relabeled, pub); err == nil {
		t.Fatal("a re-labeled set verified — the signature covers the set id")
	}

	unsigned := *d
	unsigned.Signature = ""
	if err := catalog.VerifyChallenge(&unsigned, pub); err == nil {
		t.Fatal("an unsigned dispatch verified")
	}

	otherPub, _ := genKey(t)
	if err := catalog.VerifyChallenge(d, otherPub); err == nil {
		t.Fatal("a signature verified against a key that did not sign it")
	}
}

func TestSignChallengeRejectsBadSets(t *testing.T) {
	_, priv := genKey(t)
	d := challengeFixture()
	d.Probes[0].Kind = "attention"
	if _, err := catalog.SignChallenge(d, priv); err == nil {
		t.Fatal(
			"a bad set signed — the signature must never bless a dispatch the " +
				"daemon refuses",
		)
	}
}
