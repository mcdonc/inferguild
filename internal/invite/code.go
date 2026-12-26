// The invite code: the capability the mint produces and the invitee
// redeems at signup (#120). It mints only when the attestation is
// fully signed (the store's gate owns that); this file owns the
// code's shape and its lifetime.

package invite

import (
	"crypto/rand"
	"fmt"
	"math/big"
	"regexp"
	"time"
)

// CodeTTL is how long a minted code stays redeemable. No flag: the
// issue pins four flags, and a code that outlives a week has
// stopped being an exceptional event. The expiry rides the mail and
// the confirm page, so everyone involved knows the date.
const CodeTTL = 7 * 24 * time.Hour

// alphabet is the code's draw pool and its shape's character
// class: every character is drawn without 0, 1, I, L, O — the
// sponsor reads the code aloud when the mail degrades to a
// hand-off, and the characters must not lie about what they are.
const alphabet = "23456789ABCDEFGHJKMNPQRSTUVWXYZ"

// codeShape is the minted code's shape: inv_, then ten characters
// from the alphabet. The class is the alphabet itself: a code the
// check accepts is drawn from exactly the pool the mint draws
// from, and the two cannot drift apart.
var codeShape = regexp.MustCompile(`^inv_[` + alphabet + `]{10}$`)

// ValidCode says whether code carries the minted shape. Syntax
// only: a shape-valid code can still be unknown, expired, or spent,
// which the store answers.
func ValidCode(code string) bool {
	return codeShape.MatchString(code)
}

// NewCode mints one code: 10 draws from the alphabet over
// crypto/rand — 50 bits, single-use, and dead in a week. A failing
// randomness source is a broken platform; the error is returned,
// and the caller refuses the mint rather than issuing a guessable
// code.
func NewCode() (string, error) {
	out := make([]byte, 10)
	for i := range out {
		v, err := rand.Int(rand.Reader, big.NewInt(int64(len(alphabet))))
		if err != nil {
			return "", fmt.Errorf("invite: code mint: %w", err)
		}
		out[i] = alphabet[v.Int64()]
	}
	return "inv_" + string(out), nil
}
