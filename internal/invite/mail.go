// The invite mail: the envelope the mint sends (#117, #127). The
// hall emails the invite to the sponsor-named address — the signup
// URL, the sponsor and cosigner names with the reason, the expiry.
// The code stays retrievable from the CLI, so a dead relay or a
// typo'd address degrades to a hand-off: the sponsor reads the code
// to the invitee, and nothing is lost.

package invite

import (
	"fmt"
	"strings"
	"time"
)

// Mail renders the invite mail: subject and plain-text body. The
// sponsor and cosigner names are the attestation's own — the
// invitee sees exactly who answered for them. A founder's
// self-executed invitation has cosigner == sponsor, and the body
// says that honestly instead of printing the founder twice.
//
// recipeURL is the canonical agent recipe the guildhall serves
// (#148): the mail carries the pointer, never the recipe. After
// the accept link the body prints the paste-ready agent block —
// accept, follow the recipe, pause at the member's own step — and
// the manual install one-liner as the alternative. An empty
// recipeURL (no release channel yet) omits the block: the manual
// path in JOINING.md still applies.
func Mail(
	guild, invitee, sponsor, cosigner, reason, signupURL,
	recipeURL string,
	expires time.Time,
) (subject, body string) {
	subject = "your invitation to " + guild

	var b strings.Builder
	fmt.Fprintf(&b, "You are invited to join %s.\n\n", guild)
	if sponsor == cosigner {
		fmt.Fprintf(
			&b,
			"%s — the guild's founder — invited you directly.\n\n",
			sponsor,
		)
	} else {
		fmt.Fprintf(
			&b,
			"%s invited you, and %s vouched for the invitation.\n\n",
			sponsor, cosigner,
		)
	}
	fmt.Fprintf(&b, "Why you were invited:\n\n  %s\n\n", reason)
	fmt.Fprintf(
		&b,
		"This invitation was made for one mailbox: the one this mail "+
			"arrived at. If that is not you, tell the guild before you "+
			"accept.\n\n",
	)
	fmt.Fprintf(&b, "Open this link to sign up:\n\n  %s\n\n", signupURL)
	if recipeURL != "" {
		base := strings.TrimSuffix(recipeURL, "/guild-recipe")
		fmt.Fprintf(
			&b,
			"Bring your GPU hours, if you like. Your coding agent "+
				"can do the whole setup: sign up at the link above, then "+
				"hand it this block.\n\n"+
				"  Sign up at %s (you must click it yourself).\n"+
				"  Then follow the agent recipe end to end: %s\n"+
				"  Ask me for the engine URL if the recipe cannot find "+
				"one.\n\n"+
				"Prefer to do it by hand? The same steps, typed: "+
				"fetch the binary from "+
				"%s/release/guild-<goos>-<goarch>.tar.gz — verify it "+
				"against the SHA256SUMS beside it, then extract it "+
				"(tar -xzf) — and run "+
				"`sudo ./guild attach --engine-url <your engine> "+
				"--model <id> --container <c> --path <dir> "+
				"--quant <q> --context <n> --hall %s`\n\n",
			signupURL, recipeURL, base, base,
		)
	}
	fmt.Fprintf(
		&b,
		"The invitation expires %s. The link is yours alone — whoever "+
			"holds it becomes the member, so treat it like a key.\n",
		expires.UTC().Format("2 January 2006"),
	)
	return subject, b.String()
}
