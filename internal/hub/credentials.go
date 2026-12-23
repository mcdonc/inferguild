// The node identity's mint: the payload `guild attach` carries to
// the member — a node id and its bearer token, both random
// (crypto/rand — unguessable beats sequential, and nothing here
// needs to read them back in order). The plaintext crosses the wire
// exactly once (the mint route's reply) and then lives in the
// node's state dir; the ledger's row holds it plaintext too —
// the hello compare's pre-#232 shape, kept by #232 (the
// fingerprint migration is issue #244).

package hub

import (
	"crypto/rand"
	"fmt"
)

// NewNodeCredentials mints a node identity: the id (`n_` + 8 random
// bytes, hex) and its bearer token (`ntok_` + 20 random bytes, hex).
// The caller persists both — the ledger's row and the node's state
// dir hold the same plaintext secret.
func NewNodeCredentials() (nodeID, token string, err error) {
	id, err := randomHex(8, "n_")
	if err != nil {
		return "", "", err
	}
	tok, err := randomHex(20, "ntok_")
	if err != nil {
		return "", "", err
	}
	return id, tok, nil
}

// randomHex draws n random bytes as hex with a prefix.
func randomHex(n int, prefix string) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("hub: identity mint: %w", err)
	}
	const hexdigits = "0123456789abcdef"
	out := make([]byte, 0, len(prefix)+2*n)
	out = append(out, prefix...)
	for _, v := range b {
		out = append(out, hexdigits[v>>4], hexdigits[v&0xf])
	}
	return string(out), nil
}
