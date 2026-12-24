package main

// The relay's Identify seam (#53, #133, #264): the api-key store's
// word on the presented Bearer token, plus the ledger member it
// names — and the gate that names the club's account nowhere. It
// lives in its own file because the seam carries a refusal of its
// own: a credential that resolves to the common box authenticates
// like any unknown, and the spend leg never learns the box's name.

import (
	"log/slog"
	"net/http"

	"github.com/mcdonc/inferguild/internal/apikey"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/membertoken"
)

// identifyOf builds the relay's Identify seam (#53, #133): the
// api-key store's word on the presented Bearer token, plus the
// ledger member it names — a first request from a fresh member
// EnsureMembers the account before any row or entry can carry the
// name. The prefix routes the credential: an API key (sk_) is
// looked up and its label rides out beside the member; a member
// token (mt_) and everything else refuse — the
// member token is the account root, and the OpenAI surface stopped
// taking it with #133. When the
// ensure fails (a broken store), the member keeps full service and
// nothing bills: the floor gate reads an absent balance, the row
// and the entry die on the members foreign key, and the error logs
// a request leaves behind are the loudness — the post never refuses
// (#34's rule). The stricter road, a 503 on ensure failure, stays
// out: it would let a ledger outage take the guild's whole surface
// down. memberTokens or apiKeys nil (the dev loop's --auth=false) returns nil:
// relay.New's default answers ("dev", "", true), and the seam stays
// as #17 and #33 built it.
func identifyOf(
	memberTokens membertoken.Store,
	apiKeys apikey.Store,
	led *ledger.Store,
	log *slog.Logger,
) func(*http.Request) (string, string, bool) {
	if memberTokens == nil || apiKeys == nil {
		return nil
	}
	return func(req *http.Request) (string, string, bool) {
		tok, ok := membertoken.Bearer(req)
		if !ok {
			return "", "", false
		}
		// The prefix is the routing word: an API key (sk_) is
		// one, anything else — a member token's mt_ above all —
		// is not one, and every refusal is the same
		// refusal (the relay's fixed 401; no oracle).
		if !apikey.IsToken(tok) {
			return "", "", false
		}
		member, label, ok := apiKeys.Lookup(tok)
		if !ok {
			return "", "", false
		}
		if led != nil {
			// The club's account authenticates nowhere (#264): a
			// key that names it — a legacy member's, a seeded
			// file's — is refused like any unknown, the same
			// fixed refusal and no oracle. A store that cannot be
			// consulted refuses too: the credential stores' own
			// fail-closed rule, kept.
			system, err := led.IsSystem(member)
			if err != nil {
				log.Error(
					"system check failed; refusing the credential",
					"member",
					member,
					"err",
					err,
				)
				return "", "", false
			}
			if system {
				return "", "", false
			}
			// Loud, not fatal: the metering insert and the floor
			// gate surface a broken store at their own seams; the
			// request still gets its member name.
			if err := led.EnsureMember(member); err != nil {
				log.Error(
					"ledger member not ensured",
					"member",
					member,
					"err",
					err,
				)
			}
		}
		return member, label, true
	}
}
