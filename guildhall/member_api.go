package main

// The member API (issue #157): the hall-side routes the `guild`
// command drives, so the member verbs are ordinary client calls —
// the member token authenticates every one of them, the way the
// invitations API (#117) established. One file holds the whole
// surface: redemption (join), link management (list, approve,
// deny), the address re-point, the api-key mint and revoke,
// and the tab.
//
// The member token's discipline carries here untouched: it travels in
// the Authorization header alone, is never logged, and never
// accepted on a query string. Redemption is the one public route —
// the invite code is the capability, and the minted member token is
// its answer, shown once.

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"log/slog"

	"github.com/mcdonc/inferguild/internal/account"
	"github.com/mcdonc/inferguild/internal/apikey"
	"github.com/mcdonc/inferguild/internal/credstore"
	"github.com/mcdonc/inferguild/internal/foyer"
	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/invite"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/membertoken"
)

// memberSurface is the member API's dependencies, wired once at
// boot from the pieces runServer already holds. memberTokens nil (the dev
// loop's --auth=false) mounts nothing: the member token is the root
// credential of every route here. Each route checks its own deeper
// dependency (ledger, API keys) and refuses with 503 when
// the store it needs is not open.
type memberSurface struct {
	memberTokens membertoken.Store
	apiKeys      apikey.Store
	led          *ledger.Store
	log          *slog.Logger
	// founder is the member name --founder pins as holding the
	// founder's prerogative by boot (#117). The founder acts route
	// through founderAuth beside the ledger's founding-cohort mark,
	// so the hall's first member and the assembly's late elevations
	// answer the same gate (#191).
	founder string
	// floorDefault is the assembly's floor for members without a
	// floors row — the number the tab shows when no row stands.
	floorDefault int64
	// invitesOf is the invitation rulebook's word on what this
	// member may do (#117) — the tab's eligibility badges. Nil
	// leaves the section out of the tab: the ledgerless shapes
	// that mint no invitations show none.
	invitesOf func(string) account.Invites
	// maxMembers is the guild's size cap (#280): the redeem's
	// backstop refuses a mint that would grow the guild at the
	// cap. 0 means no cap.
	maxMembers int
}

// memberWiringOf builds the member surface: mounted when a token
// store is open, nil when not. led and apiKeys may each be nil — the
// routes that need them refuse with 503, the routes that do not
// still work. founder is --founder's name, empty when the hall
// names none. maxMembers is the size cap (#280); 0 means no cap.
func memberWiringOf(
	memberTokens membertoken.Store,
	apiKeys apikey.Store,
	led *ledger.Store,
	founder string,
	floorDefault int64,
	invitesOf func(string) account.Invites,
	maxMembers int,
	log *slog.Logger,
) *memberSurface {
	if memberTokens == nil {
		return nil
	}
	return &memberSurface{
		memberTokens: memberTokens, apiKeys: apiKeys, led: led,
		founder:      founder,
		floorDefault: floorDefault, invitesOf: invitesOf,
		maxMembers: maxMembers, log: log,
	}
}

// invitesOfOf lifts the invitation surface's badges seam for the
// member API's tab: nil surface (no ledger or no member-token store) means
// the tab carries no invitation section.
func invitesOfOf(isurf *inviteSurface) func(string) account.Invites {
	if isurf == nil {
		return nil
	}
	return isurf.badgesOf
}

// mountMemberRoutes registers the member API on the guildhall's
// mux. s nil (no member-token store) registers nothing.
func mountMemberRoutes(mux *http.ServeMux, s *memberSurface) {
	if s == nil {
		return
	}
	mux.Handle("POST /invite/{code}/redeem", s.redeemHandler())
	mux.Handle("POST /nodes", s.auth(s.nodeMintHandler))
	mux.Handle("POST /account/address", s.auth(s.addressHandler))
	mux.Handle("POST /account/endorse", s.auth(s.endorseHandler))
	mux.Handle("POST /tokens", s.auth(s.tokenIssueHandler))
	mux.Handle("POST /tokens/revoke", s.auth(s.tokenRevokeHandler))
	mux.Handle("POST /members/{name}/tokens",
		s.founderAuth(s.memberTokenIssueHandler))
	mux.Handle("POST /members/{name}/tokens/revoke",
		s.founderAuth(s.memberTokenRevokeHandler))
	mux.Handle("GET /account/tab", s.auth(s.tabHandler))
}

// auth is the member-token gate, byte-identical in shape to the
// invitations surface's (#117) and the account surfaces' (#53): one
// Bearer header, one fixed 401, no oracle.
func (s *memberSurface) auth(
	next func(http.ResponseWriter, *http.Request, string),
) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		tok, ok := membertoken.Bearer(req)
		if !ok {
			s.unauthorized(w)
			return
		}
		member, ok := s.memberTokens.Lookup(tok)
		if !ok {
			s.unauthorized(w)
			return
		}
		next(w, req, member)
	})
}

func (s *memberSurface) unauthorized(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", `Bearer realm="guildhall"`)
	http.Error(w, "invalid or missing member token", http.StatusUnauthorized)
}

// founderAuth gates a founder act (#191): the member token first —
// the member surface's own gate — then the founder's name or the
// founding-cohort mark in the ledger. The member --founder pins
// holds the prerogative by boot; a member the assembly elevated
// holds it by the ledger's permanent mark. Anyone else gets the
// fixed 403: the token was good, the act is not theirs.
func (s *memberSurface) founderAuth(
	next func(http.ResponseWriter, *http.Request, string),
) http.Handler {
	return s.auth(func(w http.ResponseWriter, req *http.Request, member string) {
		if s.founder != "" && member == s.founder {
			next(w, req, member)
			return
		}
		if !s.needLedger(w) {
			return
		}
		_, elevated, ok, err := s.led.MemberFacts(member)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if !ok || !elevated {
			http.Error(w,
				"the founding cohort alone may act here — the member token is "+
					"good, the act is not theirs",
				http.StatusForbidden)
			return
		}
		next(w, req, member)
	})
}

// memberGateOf hands another surface the member-token gate: the
// leaderboard mounts through it (#267) — the board is the
// members' read, and a token opens it, not the URL. Any member's
// token serves; the board is guild-wide, not self-scoped. A nil
// surface (no member-token store, the dev loop's --auth=false)
// answers nil, and the caller keeps the unauthenticated posture
// the dev loop runs on.
func memberGateOf(s *memberSurface) func(http.Handler) http.Handler {
	if s == nil {
		return nil
	}
	return func(next http.Handler) http.Handler {
		return s.auth(
			func(w http.ResponseWriter, req *http.Request, _ string) {
				next.ServeHTTP(w, req)
			},
		)
	}
}

// founderGateOf hands another surface the founder's gate: the
// proposal routes mount through it (#191) instead of their own
// phase-0 locality posture. A nil surface (no member-token store, the dev
// loop's --auth=false) answers nil, and the caller keeps the
// unauthenticated posture the dev loop runs on. Every authorized
// call logs the founder who acted — locality used to imply the
// founder's machine; the token names them now.
func founderGateOf(s *memberSurface) func(http.Handler) http.Handler {
	if s == nil {
		return nil
	}
	return func(next http.Handler) http.Handler {
		return s.founderAuth(
			func(w http.ResponseWriter, req *http.Request, member string) {
				s.log.Info("founder act",
					"member", member, "route", req.Method+" "+req.URL.Path)
				next.ServeHTTP(w, req)
			},
		)
	}
}

// needLedger gates the routes that read or write the ledger: a
// guildhall without one refuses with 503 — numbers and records it
// cannot derive are ones it must not invent (the account surface's
// rule).
func (s *memberSurface) needLedger(w http.ResponseWriter) bool {
	if s.led != nil {
		return true
	}
	http.Error(w, "no ledger is open (--ledger names no store)",
		http.StatusServiceUnavailable)
	return false
}

// needTokens gates the token routes: a guildhall without the
// api-keys store (the dev loop's --auth=false) mints nothing.
func (s *memberSurface) needTokens(w http.ResponseWriter) bool {
	if s.apiKeys != nil {
		return true
	}
	http.Error(w, "no api-member-token store is open (--api-keys names no file)",
		http.StatusServiceUnavailable)
	return false
}

// decodeBody reads one JSON object of at most 64 KiB into v — the
// invitations API's cap, kept.
func decodeBody(w http.ResponseWriter, req *http.Request, v any) bool {
	dec := json.NewDecoder(io.LimitReader(req.Body, 1<<16))
	if err := dec.Decode(v); err != nil {
		http.Error(w, "the body is one JSON object", http.StatusBadRequest)
		return false
	}
	return true
}

// ---------------------------------------------------------------- join

// redeemBody is POST /invite/{code}/redeem's shape: the display
// name the new member goes by. It must be the attested invitee —
// the sponsor vouched for that person, and the invitation mints
// that member, not another (#120's rule).
type redeemBody struct {
	Name string `json:"name"`
}

// redeemReply is the mint's answer. The token is in it once — this
// response is the only place the plaintext ever travels after the
// mint, and the route never logs it.
type redeemReply struct {
	Member string `json:"member"`
	Token  string `json:"token"`
}

// redeemHandler serves POST /invite/{code}/redeem — the signup on
// rails (#120), mounted when a ledger and a token store are both
// open. The code is the capability; the name must be the attested
// invitee. liveRedeemable judges the code, grantRedeemed runs the
// mint; the handler is the wiring between them.
func (s *memberSurface) redeemHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "POST to redeem an invite code",
				http.StatusMethodNotAllowed)
			return
		}
		if s.led == nil {
			http.Error(w, "no ledger is open (--ledger names no store)",
				http.StatusServiceUnavailable)
			return
		}
		inv, ok := s.liveRedeemable(w, req.PathValue("code"))
		if !ok {
			return
		}
		var body redeemBody
		if !decodeBody(w, req, &body) {
			return
		}
		name := strings.TrimSpace(body.Name)
		if name == "" {
			http.Error(w, "the redeem needs the member's display name",
				http.StatusBadRequest)
			return
		}
		if name != inv.Invitee {
			http.Error(
				w,
				"the name is not the attested invitee — the invitation "+
					"mints "+inv.Invitee+", the person the sponsor vouched for",
				http.StatusForbidden,
			)
			return
		}
		if !s.capGate(w, name) {
			return
		}
		s.grantRedeemed(w, inv, name)
	})
}

// capGate refuses the redeem when the size cap holds and the mint
// would grow the guild (#280): the rulebook's sentence goes out at
// 409 and the code stays live for when a slot opens; a store fault
// is the fixed sentence, the truth the log's — the public route's
// rule, shared.
func (s *memberSurface) capGate(
	w http.ResponseWriter,
	invitee string,
) bool {
	err := admitGate(s.led, s.maxMembers, invitee)
	if err == nil {
		return true
	}
	var full *invite.GuildFull
	if errors.As(err, &full) {
		http.Error(w, err.Error(), http.StatusConflict)
		return false
	}
	s.log.Error("redeem refused on the hall's side",
		"member", invitee, "err", err)
	http.Error(w, "the hall could not complete the redeem — try again",
		http.StatusInternalServerError)
	return false
}

// liveRedeemable judges one invite code: the minted shape, a real
// minted row, unspent, unexpired. Every refusal writes its own
// response; ok false means stop.
func (s *memberSurface) liveRedeemable(
	w http.ResponseWriter,
	code string,
) (*ledger.Invitation, bool) {
	if !inviteCodeShapeOK(code) {
		http.Error(w, foyer.ErrInviteUnknown.Error(), http.StatusNotFound)
		return nil, false
	}
	inv, err := s.led.InvitationByCode(code)
	if err != nil {
		// A store failure's text carries paths this public route's
		// audience must not read: the fixed sentence goes out, the
		// truth goes to the log (the signup seam's rule, shared).
		s.log.Error("redeem failed on the hall's side",
			"code", code, "err", err)
		http.Error(w, "the hall could not complete the redeem — try again",
			http.StatusInternalServerError)
		return nil, false
	}
	if inv == nil || inv.Status != ledger.StatusMinted || inv.GrantedAt != "" {
		http.Error(w, foyer.ErrInviteUnknown.Error(), http.StatusNotFound)
		return nil, false
	}
	expires, perr := time.Parse(time.RFC3339Nano, inv.Expires)
	if perr != nil {
		// A corrupt row reads as unknown — the confirm lookup's and
		// the signup seam's answer for the same bytes, so the three
		// readers of one row agree.
		http.Error(w, foyer.ErrInviteUnknown.Error(), http.StatusNotFound)
		return nil, false
	}
	if !time.Now().Before(expires) {
		http.Error(w, foyer.ErrInviteExpired.Error(), http.StatusGone)
		return nil, false
	}
	return inv, true
}

// grantRedeemed runs the mint: member row, token hash, and grant
// in one transaction (#232) — the grant records the token's
// fingerprint (#120), so the ledger's chain answers for the
// account down to the token it minted. The token's plaintext
// exists in this reply and nowhere else — the table holds its
// hash, the log nothing at all. A lost grant (a concurrent
// redemption won) rolls the whole transaction back: a code grants
// exactly once, and the loser leaves with nothing.
func (s *memberSurface) grantRedeemed(
	w http.ResponseWriter,
	inv *ledger.Invitation,
	name string,
) {
	// The mint is one transaction (#232): the member row, the
	// token's hash, and the grant row ride together, so the
	// once-gate's loser leaves nothing behind — the pre-#232
	// handler undid the token by hand, and a failed undo left a
	// live token nobody owned. The plaintext exists in this reply
	// and nowhere else: the table holds its hash, the log nothing.
	tok, hashHex, err := membertoken.Mint(name)
	if err != nil {
		s.log.Error("redeem failed to mint the token", "member", name,
			"err", err)
		http.Error(w, "the hall could not complete the redeem — try again",
			http.StatusInternalServerError)
		return
	}
	if err := s.led.GrantRedeemed(inv.ID, name, hashHex); err != nil {
		if errors.Is(err, ledger.ErrInvitationSpent) {
			http.Error(w,
				"this invitation was already used or has just expired — "+
					"a code grants exactly once",
				http.StatusConflict,
			)
			return
		}
		s.log.Error("redeem failed to record the mint", "member", name,
			"invite", inv.ID, "err", err)
		http.Error(w, "the hall could not complete the redeem — try again",
			http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(redeemReply{Member: name, Token: tok})
}

// inviteCodeShapeOK mirrors foyer's shape gate without importing
// the page package's handler world: the minted shape is inv_ plus
// ten characters, digits and uppercase letters (no 0, 1, O, I).
func inviteCodeShapeOK(code string) bool {
	if len(code) != len("inv_")+10 || !strings.HasPrefix(code, "inv_") {
		return false
	}
	for _, c := range code[len("inv_"):] {
		switch {
		case c >= '2' && c <= '9', c >= 'A' && c <= 'Z':
		default:
			return false
		}
	}
	return true
}

// ---------------------------------------------------------------- nodes

// ErrNodeQuotaSentence is the quota's client-facing shape: a
// fixed sentence, the store's own words never reaching the wire.
// The remedy it names is the real one: re-running attach adopts
// a standing identity (it never re-mints), and --mint is the
// deliberate escape hatch.
const ErrNodeQuotaSentence = "this account holds its quota of " +
	"live node identities — re-running guild attach keeps a " +
	"standing identity instead of minting; a fresh one needs the " +
	"founder's member disable, which also sweeps the member's " +
	"tokens and keys (a member-side revoke is #245)"

// nodeMintHandler serves POST /nodes (#242): the member mints a node
// identity for their own account — the one hall-side act of
// attaching a machine. The member token authorizes it (the trust
// decision was the invitation's); the mint's own gate is the
// member's quota (MaxNodeTokensPerMember — an unbounded generator
// of live credentials is an unbounded generator of secrets).
// Revocation is one ledger row, and the account root never reaches
// the node's daemon. The reply carries the plaintext token once
// and the log carries nothing; the ledger's node_tokens row holds
// the token's fingerprint (#244) — a read of the database yields
// no usable credential.
func (s *memberSurface) nodeMintHandler(
	w http.ResponseWriter,
	req *http.Request,
	member string,
) {
	if req.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	if !s.needLedger(w) {
		return
	}
	nodeID, token, err := hub.NewNodeCredentials()
	if err != nil {
		s.log.Error("node mint failed", "member", member, "err", err)
		http.Error(w, "the mint failed — try again",
			http.StatusInternalServerError)
		return
	}
	nt := credstore.NewNodeTokens(s.led)
	if err := nt.MintBound(nodeID, token, member); err != nil {
		if errors.Is(err, credstore.ErrNodeQuota) {
			http.Error(w, ErrNodeQuotaSentence, http.StatusConflict)
			return
		}
		s.log.Error("node mint failed", "member", member, "err", err)
		http.Error(w, "the mint failed — try again",
			http.StatusInternalServerError)
		return
	}
	s.log.Info("node minted", "node_id", nodeID, "member", member)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(map[string]string{
		"member": member, "node_id": nodeID, "token": token,
	})
}

// ---------------------------------------------------------------- address

// addressBody is POST /account/address's shape: the new mailbox.
type addressBody struct {
	Address string `json:"address"`
}

// addressHandler serves POST /account/address — #128's act: the
// member re-points their address, self-executing, never verified.
// The record is the ledger's member_events row (kind "address"),
// visible in the tab like every other member event.
func (s *memberSurface) addressHandler(
	w http.ResponseWriter,
	req *http.Request,
	member string,
) {
	if req.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	if !s.needLedger(w) {
		return
	}
	var body addressBody
	if !decodeBody(w, req, &body) {
		return
	}
	addr := strings.TrimSpace(body.Address)
	if !invite.ValidEmail(addr) {
		http.Error(w, "that is not an address — one @, no spaces, "+
			"both halves present", http.StatusBadRequest)
		return
	}
	if err := s.led.EnsureMember(member); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if err := s.led.RecordAddress(member, addr); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(map[string]string{"member": member, "address": addr})
}

// ---------------------------------------------------------------- endorsements

// endorseBody is POST /account/endorse's shape: the member the
// caller vouches for.
type endorseBody struct {
	Member string `json:"member"`
}

// endorseHandler serves POST /account/endorse — #275's act: the
// member vouches for another member ("I know Dana"), and the
// vouched member's nodes take the caller's trusted-tier requests.
// The record is the ledger's member_events row (kind "endorse"),
// visible in the tab like every other member event; the router
// reads the rows into a set at dispatch. A member may endorse
// themselves — their own machine is the local tier's business, but
// the vouch is theirs to give.
func (s *memberSurface) endorseHandler(
	w http.ResponseWriter,
	req *http.Request,
	member string,
) {
	if req.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	if !s.needLedger(w) {
		return
	}
	var body endorseBody
	if !decodeBody(w, req, &body) {
		return
	}
	target := strings.TrimSpace(body.Member)
	if target == "" {
		http.Error(w, "endorsement needs a member to endorse", http.StatusBadRequest)
		return
	}
	if err := s.led.EnsureMember(member); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	// The vouch names somebody: an unknown target is the route's
	// honest 404, before the write.
	if _, _, ok, err := s.led.MemberFacts(target); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	} else if !ok {
		http.Error(w, "no member named "+target, http.StatusNotFound)
		return
	}
	if err := s.led.RecordEndorsement(member, target); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(map[string]string{"member": member, "endorsed": target})
}

// ---------------------------------------------------------------- tokens

// tokenIssueBody is POST /tokens' shape: the label naming the app.
type tokenIssueBody struct {
	Label string `json:"label"`
}

// tokenIssueHandler serves POST /tokens — #154's mint path,
// member-side: the member token mints an API key for the
// caller's own account, one label per app. The founder hand-carry
// dies. The plaintext rides this reply alone; the store keeps its
// hash.
func (s *memberSurface) tokenIssueHandler(
	w http.ResponseWriter,
	req *http.Request,
	member string,
) {
	if req.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	if !s.needTokens(w) {
		return
	}
	var body tokenIssueBody
	if !decodeBody(w, req, &body) {
		return
	}
	// The store's own label rule routes a bad label to the client's
	// 400; what slips past it is a store failure — the mint route's
	// 500. One implementation, no drift.
	label := strings.TrimSpace(body.Label)
	if err := apikey.CheckLabel(label); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	tok, err := s.apiKeys.Issue(member, label)
	if err != nil {
		// A label fault was refused above; what is left is a store
		// failure — the mint route's 500, not a client mistake.
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(map[string]string{
		"member": member, "label": label, "token": tok,
	})
}

// tokenRevokeBody is POST /tokens/revoke's shape: the plaintext
// token to kill.
type tokenRevokeBody struct {
	Token string `json:"token"`
}

// tokenRevokeHandler serves POST /tokens/revoke: the member kills
// one of their own API keys by its plaintext. A token bound
// to another member is a 404 — the reply says nothing about whose
// it was (no oracle), and the caller's own tokens stand.
func (s *memberSurface) tokenRevokeHandler(
	w http.ResponseWriter,
	req *http.Request,
	member string,
) {
	if req.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	if !s.needTokens(w) {
		return
	}
	var body tokenRevokeBody
	if !decodeBody(w, req, &body) {
		return
	}
	tok := strings.TrimSpace(body.Token)
	if tok == "" {
		http.Error(w, "the revoke needs the token", http.StatusBadRequest)
		return
	}
	owner, _, ok := s.apiKeys.Lookup(tok)
	if !ok || owner != member {
		http.Error(w, "no such token on your account", http.StatusNotFound)
		return
	}
	if err := s.apiKeys.Revoke(tok); err != nil {
		// The only way past the ownership check is a concurrent
		// revoke deleting it first — the caller's goal is already
		// met, so the answer is the same success. Revoke here is
		// idempotent: gone is gone, whoever said it first.
		s.log.Info("token revoke raced a concurrent revoke; answering "+
			"the same success", "member", member)
	}
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(map[string]string{"status": "revoked"})
}

// memberTokenIssueHandler serves POST /members/{name}/tokens
// (#191): the founder mints an API key for another member.
// POST /tokens mints the caller's own (#154, #157); this is the
// same mint with the member read from the path and the founder's
// token on the call. The target must be a member the ledger knows
// — a token for a ghost is a metering row nobody can reconcile.
func (s *memberSurface) memberTokenIssueHandler(
	w http.ResponseWriter,
	req *http.Request,
	founder string,
) {
	if req.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	if !s.needTokens(w) {
		return
	}
	if !s.needLedger(w) {
		return
	}
	name := strings.TrimSpace(req.PathValue("name"))
	if name == "" {
		http.Error(w, "the mint needs a member", http.StatusBadRequest)
		return
	}
	if _, _, ok, err := s.led.MemberFacts(name); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	} else if !ok {
		http.Error(w, "no member "+name+" in the ledger",
			http.StatusNotFound)
		return
	}
	var body tokenIssueBody
	if !decodeBody(w, req, &body) {
		return
	}
	label := strings.TrimSpace(body.Label)
	if err := apikey.CheckLabel(label); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	tok, err := s.apiKeys.Issue(name, label)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.log.Info("founder minted an API key",
		"founder", founder, "member", name, "label", label)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(map[string]string{
		"member": name, "label": label, "token": tok,
	})
}

// memberTokenRevokeBody is the founder revoke's shape: the label
// names the app, the path names the member (#186).
type memberTokenRevokeBody struct {
	Label string `json:"label"`
}

// memberTokenRevokeHandler serves POST /members/{name}/tokens/
// revoke (#186's founder half, moved behind the member token by
// #191): the founder kills a member's app token by the two names
// the store records beside every hash — the member from the path,
// the label from the body. No plaintext changes hands; the leak
// report names the app, not the secret. A member/label pair the
// store does not know is the honest 404.
func (s *memberSurface) memberTokenRevokeHandler(
	w http.ResponseWriter,
	req *http.Request,
	founder string,
) {
	if req.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	if !s.needTokens(w) {
		return
	}
	name := strings.TrimSpace(req.PathValue("name"))
	if name == "" {
		http.Error(w, "the revoke needs a member", http.StatusBadRequest)
		return
	}
	var body memberTokenRevokeBody
	if !decodeBody(w, req, &body) {
		return
	}
	label := strings.TrimSpace(body.Label)
	if label == "" {
		http.Error(w, "the revoke needs the label", http.StatusBadRequest)
		return
	}
	n, err := s.apiKeys.RevokeLabeled(name, label)
	if err != nil {
		if errors.Is(err, apikey.ErrNoneLabeled) {
			http.Error(w, "no API key of "+name+" carries the label "+
				label, http.StatusNotFound)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.log.Info("founder revoked API keys",
		"founder", founder, "member", name, "label", label, "revoked", n)
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(map[string]any{
		"status": "revoked", "revoked": n, "member": name, "label": label,
	})
}

// ---------------------------------------------------------------- tab

// tabEntry is one journal line as the tab carries it.
type tabEntry struct {
	ID     int64  `json:"id"`
	Debit  string `json:"debit"`
	Credit string `json:"credit"`
	Groats int64  `json:"groats"`
	Kind   string `json:"kind"`
	Job    string `json:"job,omitempty"`
	Node   string `json:"node,omitempty"`
	Model  string `json:"model,omitempty"`
	Voided bool   `json:"voided,omitempty"`
	Note   string `json:"note,omitempty"`
}

// tabProposal is one proposal record as the tab carries it.
type tabProposal struct {
	ID         int64  `json:"id"`
	Model      string `json:"model"`
	Container  string `json:"container"`
	Quant      string `json:"quant"`
	Context    int    `json:"context"`
	Status     string `json:"status"`
	Reason     string `json:"reason,omitempty"`
	ProposedAt string `json:"proposed_at"`
	DecidedAt  string `json:"decided_at,omitempty"`
	Files      int    `json:"files"`
}

// tabEvent is one member event as the tab carries it.
type tabEvent struct {
	TS     string `json:"ts"`
	Kind   string `json:"kind"`
	Detail string `json:"detail"`
}

// tabReply is GET /account/tab's whole answer: the numbers, the
// newest entries, the proposal records, and the member events —
// the pull-record view (#157), the account's facts in machine
// shape. Invitations carries the rulebook's badges (#117) when the
// invitation surface is mounted (#158: the page that rendered them
// is gone; the tab is the member's read).
type tabReply struct {
	Member      string           `json:"member"`
	Balance     int64            `json:"balance"`
	Floor       int64            `json:"floor"`
	Earnings    int64            `json:"earnings"`
	Address     string           `json:"address,omitempty"`
	Invitations *account.Invites `json:"invitations,omitempty"`
	Entries     []tabEntry       `json:"entries"`
	Proposals   []tabProposal    `json:"proposals"`
	Events      []tabEvent       `json:"events"`
}

// badgesFor lifts the invitation rulebook's word into the tab's
// optional section: nil seam (no invitation surface) or an empty
// verdict both leave the section out — an absent rulebook reads as
// absent, not as three noes.
func (s *memberSurface) badgesFor(member string) *account.Invites {
	if s.invitesOf == nil {
		return nil
	}
	if b := s.invitesOf(member); b != (account.Invites{}) {
		return &b
	}
	return nil
}

// tabHandler serves GET /account/tab — the member's records in one
// pull: the ledger numbers (the account surface's projection), the
// newest journal lines that name them, their proposal records, and
// their member events. Everything in it is the caller's own; the
// member token is the only credential that opens it.
func (s *memberSurface) tabHandler(
	w http.ResponseWriter,
	req *http.Request,
	member string,
) {
	if req.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}
	if !s.needLedger(w) {
		return
	}
	if err := s.led.EnsureMember(member); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	bal, err := s.led.Balance(member)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	floor := s.floorDefault
	if f, ok, err := s.led.Floor(member); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	} else if ok {
		floor = f
	}
	earn, err := s.led.Earnings(member)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	// The mailbox on file (#128): the page's address line in
	// machine shape — the latest change, else the attestation, else
	// absent (omitempty).
	addr, _, aerr := s.led.AddressOf(member)
	if aerr != nil {
		http.Error(w, aerr.Error(), http.StatusInternalServerError)
		return
	}
	rows, err := s.led.EntriesFor(member, 0)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	entries := make([]tabEntry, 0, len(rows))
	for _, r := range rows {
		entries = append(entries, tabEntry{
			ID: r.ID, Debit: r.Debit, Credit: r.Credit, Groats: r.Groats,
			Kind: r.Kind, Job: r.Job, Node: r.Node, Model: r.Model,
			Voided: r.Voided, Note: r.Note,
		})
	}
	props, err := s.led.ProposalsFor(member)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	proposals := make([]tabProposal, 0, len(props))
	for _, p := range props {
		proposals = append(proposals, tabProposal{
			ID: p.ID, Model: p.Model, Container: p.Container,
			Quant: p.Quant, Context: p.Context, Status: p.Status,
			Reason: p.Reason, ProposedAt: p.ProposedAt,
			DecidedAt: p.DecidedAt, Files: len(p.Files),
		})
	}
	events, err := s.led.Events(member)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	evs := make([]tabEvent, 0, len(events))
	for _, e := range events {
		evs = append(evs, tabEvent{TS: e.TS, Kind: e.Kind, Detail: e.Detail})
	}
	badges := s.badgesFor(member)
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(tabReply{
		Member: member, Balance: bal, Floor: floor, Earnings: earn,
		Address:     addr,
		Invitations: badges,
		Entries:     entries, Proposals: proposals, Events: evs,
	})
}
