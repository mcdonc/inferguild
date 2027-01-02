// The invite mail: the envelope the mint sends (#117, #127). The
// hall emails the invite to the sponsor-named address — the signup
// URL, the docs pointer, the recipe pointer (#482, #596), the
// sponsor and cosigner names with the reason, the expiry.
// The code stays retrievable from the CLI, so a dead relay or a
// typo'd address degrades to a hand-off: the sponsor reads the code
// to the invitee, and nothing is lost.

package invite

import (
	"fmt"
	"strings"
	"time"
)

// DocsURL is the published guild docs. One fixed URL for every
// hall — the docs site is one site, not per-hall config the way
// the signup URL is.
const DocsURL = "https://mcdonc.github.io/inferguild/"

// RecipeURL is the pointer to the agent recipe (#482): a dedicated
// docs page (#596), one fixed URL for every hall. The mail carries
// the pointer, never the recipe, so the steps age with the
// software. The recipe keeps a <guildhall> placeholder for the
// attach step: the docs page cannot know a member's hall URL.
const RecipeURL = "https://mcdonc.github.io/inferguild/recipe/"

// Mail renders the invite mail: subject and plain-text body. The
// sponsor and cosigner names are the attestation's own — the
// invitee sees exactly who answered for them. A founder's
// self-executed invitation has cosigner == sponsor, and the body
// says that honestly instead of printing the founder twice.
func Mail(
	guild, invitee, sponsor, cosigner, reason, signupURL string,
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
	fmt.Fprintf(&b, "The guild's docs live at:\n\n  %s\n\n", DocsURL)
	fmt.Fprintf(
		&b,
		"After you sign up, let your coding agent set up the "+
			"machine. The agent recipe lives at:\n\n  %s\n\n",
		RecipeURL,
	)
	fmt.Fprintf(
		&b,
		"The invitation expires %s. The link is yours alone — whoever "+
			"holds it becomes the member, so treat it like a key.\n",
		expires.UTC().Format("2 January 2006"),
	)
	return subject, b.String()
}
