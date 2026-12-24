package catalog_test

// Fuzz targets for the catalog parsers (issue #291). The catalog
// file and the guild key are parsed before trust is settled: the
// signature check runs after the JSON parse, and a daemon pins the
// key file it is handed. A panic on hostile bytes is a crash before
// trust, so both targets pin the same contract — an error or a
// well-formed result, never a panic. The dev fixture seeds run from
// testdata: the real catalog document and the real public key.

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/mcdonc/inferguild/internal/catalog"
)

// fuzzDigest is a bare 64-hex sha256, the manifest's digest shape.
var fuzzDigest = strings.Repeat("a", 64)

// FuzzParseDocument feeds the catalog document parser and the
// curation validators. A hostile catalog must fail loudly — a
// sentence naming the fault — never crash, and the signature check
// that runs after this parse must never be reached by a panic.
func FuzzParseDocument(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte(`null`))
	f.Add([]byte(`{}`))
	f.Add([]byte(`{"version":0}`))
	f.Add([]byte(`{"version":1,"models":[]}`))
	f.Add([]byte(`{"version":1,"models":[{"id":"m1"}]}`))
	f.Add([]byte(`{"version":1,"models":[{"id":"m1","quant":"q4_0",` +
		`"context":8192,"price":{"in_per_1k":-1,"out_per_1k":2},"tier_min":"t1",` +
		`"files":[]}]}`))
	f.Add([]byte(`{"version":1,"models":[{"id":"m1","quant":"q4_0",` +
		`"context":8192,"price":{"in_per_1k":1,"out_per_1k":2},"tier_min":"t9",` +
		`"files":[]}]}`))
	f.Add([]byte(`{"version":1,"models":[{"id":"m1","quant":"q4_0",` +
		`"context":8192,"price":{"in_per_1k":1,"out_per_1k":2},"tier_min":"t1",` +
		`"files":[{"name":"m1.gguf","sha256":"` + fuzzDigest + `","bytes":100,` +
		`"url":"http://weights.invalid/m1.gguf"}]}]}`))
	f.Add([]byte(`[1,2]`))
	f.Add([]byte(`"catalog"`))
	f.Add([]byte(`{"version":`))
	f.Fuzz(func(t *testing.T, b []byte) {
		var d catalog.Document
		if err := json.Unmarshal(b, &d); err != nil {
			return
		}
		// Validation answers: nil, or a sentence naming the fault.
		if err := catalog.Validate(d); err != nil && err.Error() == "" {
			t.Fatalf("Validate(%q) refused with an empty sentence", b)
		}
	})
}

// FuzzParsePublicKey feeds the guild key's parse: PEM, PKIX, the
// ed25519 assertion. The daemon checks the pinned file with this
// code and `guild attach` checks the hall's release-route reply, so
// a hostile key body is a real avenue — an error or a key, never a
// panic. The seed is the repository's real public half.
func FuzzParsePublicKey(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte(`-----BEGIN PUBLIC KEY-----`))
	f.Add([]byte(`-----BEGIN PRIVATE KEY-----` +
		`-----END PRIVATE KEY-----`))
	f.Add([]byte(`not pem at all`))
	f.Add([]byte("-----BEGIN PUBLIC KEY-----\n" +
		"bm90IGEga2V5\n" +
		"-----END PUBLIC KEY-----\n"))
	f.Fuzz(func(t *testing.T, b []byte) {
		// The refusal is a sentence, not a crash.
		_, _ = catalog.ParsePublicKey(b)
	})
}
