package challenge

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/mcdonc/inferguild/internal/catalog"
	"github.com/mcdonc/inferguild/protocol"
)

func fixtureDoc() document {
	zero := 0.0
	return document{
		Version: 1,
		Models: []modelSets{{
			Model: "m-q4",
			Variants: [][]protocol.ChallengeProbe{
				{
					{ID: "p_profile", Kind: protocol.ChallengeLogprob,
						Messages: []protocol.ChatMessage{
							{
								Role: "user",
								Content: json.RawMessage(
									`"Repeat after me: alpha beta gamma."`,
								),
							},
						},
						MaxTokens: 24, Temperature: &zero, TopLogprobs: 5},
					{ID: "p_canary", Kind: protocol.ChallengeCanary,
						Messages: []protocol.ChatMessage{
							{
								Role:    "user",
								Content: json.RawMessage(`"Say gamma."`),
							},
						},
						MaxTokens: 8},
				},
				{
					{ID: "p_profile_b", Kind: protocol.ChallengeLogprob,
						Messages: []protocol.ChatMessage{
							{
								Role: "user",
								Content: json.RawMessage(
									`"Count: one two three."`,
								),
							},
						},
						MaxTokens: 16, Temperature: &zero, TopLogprobs: 3},
					{ID: "p_canary_b", Kind: protocol.ChallengeCanary,
						Messages: []protocol.ChatMessage{
							{
								Role:    "user",
								Content: json.RawMessage(`"Say three."`),
							},
						},
						MaxTokens: 8},
				},
			},
		}},
	}
}

func writeFixture(t *testing.T, d document) string {
	t.Helper()
	b, err := json.Marshal(d)
	if err != nil {
		t.Fatalf("marshal fixture: %v", err)
	}
	path := filepath.Join(t.TempDir(), "challenges.json")
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	return path
}

func testKey(t *testing.T) (ed25519.PrivateKey, ed25519.PublicKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	return priv, pub
}

func openFixture(t *testing.T, d document, key ed25519.PrivateKey) *Store {
	t.Helper()
	st, err := Open(StoreConfig{Path: writeFixture(t, d), Key: key})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	return st
}

func TestOpenSignsTheLiveSet(t *testing.T) {
	priv, pub := testKey(t)
	st := openFixture(t, fixtureDoc(), priv)

	if st.Size() != 1 {
		t.Fatalf("store covers %d models, want 1", st.Size())
	}
	set, ok := st.Current("m-q4")
	if !ok {
		t.Fatal("the covered model has no live set")
	}
	if set.Model != "m-q4" || set.Signature == "" || len(set.Probes) != 2 {
		t.Fatalf("live set is %+v", set)
	}

	if err := catalog.VerifyChallenge(&set, pub); err != nil {
		t.Fatalf("the live set does not verify: %v", err)
	}

	if _, ok := st.Current("other-model"); ok {
		t.Error("an uncovered model produced a set")
	}
}

func TestOpenRefusesBadFiles(t *testing.T) {
	priv, _ := testKey(t)
	for name, mutate := range map[string]func(*document){
		"version zero":   func(d *document) { d.Version = 0 },
		"no models":      func(d *document) { d.Models = nil },
		"empty model id": func(d *document) { d.Models[0].Model = "" },
		"duplicate model": func(d *document) {
			d.Models = append(d.Models, d.Models[0])
		},
		"no variants":   func(d *document) { d.Models[0].Variants = nil },
		"empty variant": func(d *document) { d.Models[0].Variants[0] = nil },
		"bad probe": func(d *document) {
			d.Models[0].Variants[0][0].TopLogprobs = 0
		},
		"bad tokens": func(d *document) {
			d.Models[0].Variants[0][0].MaxTokens = protocol.MaxChallengeTokens + 1
		},
	} {
		d := fixtureDoc()
		mutate(&d)
		if _, err := Open(
			StoreConfig{Path: writeFixture(t, d), Key: priv},
		); err == nil {
			t.Errorf("%s: the file was accepted", name)
		}
	}
}

func TestOpenRefusesWrongKey(t *testing.T) {
	if _, err := Open(
		StoreConfig{Path: writeFixture(t, fixtureDoc()), Key: nil},
	); err == nil {
		t.Error("a wrong-size key was accepted")
	}
	if _, err := Open(StoreConfig{
		Path: "",
		Key:  ed25519.PrivateKey(make([]byte, ed25519.PrivateKeySize)),
	}); err == nil {
		t.Error("an unnamed file was accepted")
	}
}

func TestRotateAdvancesVariantAndResigns(t *testing.T) {
	priv, pub := testKey(t)
	st := openFixture(t, fixtureDoc(), priv)

	before, _ := st.Current("m-q4")
	if n := st.Rotate(); n != 1 {
		t.Fatalf("rotated %d sets, want 1", n)
	}
	after, _ := st.Current("m-q4")

	if after.Challenge == before.Challenge {
		t.Error("rotation kept the set id — a replayed answer would land")
	}
	if after.Probes[0].ID != "p_profile_b" {
		t.Errorf(
			"rotation did not advance the variant; first probe is %q",
			after.Probes[0].ID,
		)
	}
	if err := catalog.VerifyChallenge(&after, pub); err != nil {
		t.Fatalf("the rotated set does not verify: %v", err)
	}

	if n := st.Rotate(); n != 1 {
		t.Fatalf("second rotation moved %d sets, want 1", n)
	}
	wrapped, _ := st.Current("m-q4")
	if wrapped.Probes[0].ID != "p_profile" {
		t.Errorf(
			"the pool did not wrap; first probe is %q",
			wrapped.Probes[0].ID,
		)
	}
	if wrapped.Challenge == after.Challenge {
		t.Error("the wrapped rotation reused the set id")
	}
}

func TestRotateSingleVariantChangesOnlyTheID(t *testing.T) {
	priv, pub := testKey(t)
	d := fixtureDoc()
	d.Models[0].Variants = d.Models[0].Variants[:1]
	st := openFixture(t, d, priv)

	before, _ := st.Current("m-q4")
	st.Rotate()
	after, _ := st.Current("m-q4")

	if after.Challenge == before.Challenge {
		t.Error("a one-variant rotation kept the set id")
	}
	if len(after.Probes) != len(before.Probes) {
		t.Errorf("probes changed under a one-variant pool")
	}
	if err := catalog.VerifyChallenge(&after, pub); err != nil {
		t.Fatalf("the rotated set does not verify: %v", err)
	}
}

func TestOpenRefusesBrokenFiles(t *testing.T) {
	priv, _ := testKey(t)
	dir := t.TempDir()

	if _, err := Open(StoreConfig{
		Path: filepath.Join(dir, "gone.json"), Key: priv,
	}); err == nil {
		t.Error("a missing challenge file opened")
	}

	garbage := filepath.Join(dir, "garbage.json")
	if err := os.WriteFile(garbage, []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(StoreConfig{Path: garbage, Key: priv}); err == nil {
		t.Error("a garbage challenge file opened")
	}
}

func TestOpenRefusesAnUnsignableSet(t *testing.T) {
	priv, _ := testKey(t)
	d := fixtureDoc()
	// A probe the signature's validation refuses: an id the set's
	// own discipline requires.
	d.Models[0].Variants[0][0].ID = ""
	if _, err := Open(StoreConfig{
		Path: writeFixture(t, d), Key: priv,
	}); err == nil {
		t.Error("an unsignable set opened")
	}
}
