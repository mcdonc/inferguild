package main

// The member API (issue #157): the hall-side routes the `guild`
// command drives, so the member verbs are ordinary client calls —
// the member token authenticates every one of them, the way the
// invitations API (#117) established. One file holds the whole
// surface: redemption (join), the node identity's mint, list, and
// revoke (#242, #245), the address re-point, the api-key mint and
// revoke, and the tab.
//
// The member token's discipline carries here untouched: it travels in
// the Authorization header alone, is never logged, and never
// accepted on a query string. Redemption is the one public route —
// the invite code is the capability, and the minted member token is
// its answer, shown once.

import (
	"context"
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
	invitesOf func(context.Context, string) account.Invites
	// maxMembers is the guild's size cap (#280): the redeem's
	// backstop refuses a mint that would grow the guild at the
	// cap. 0 means no cap.
	maxMembers int
	// onRedeem is the on-redeem hook (#573): the deployment's
	// command the hall execs after the JSON redeem route's grant
	// commits. nil (the flag unset) mounts nothing.
	onRedeem *onRedeemHook
}

func memberWiringOf(
	memberTokens membertoken.Store,
	apiKeys apikey.Store,
	led *ledger.Store,
	founder string,
	floorDefault int64,
	invitesOf func(context.Context, string) account.Invites,
	maxMembers int,
	onRedeem *onRedeemHook,
	log *slog.Logger,
) *memberSurface {
	if memberTokens == nil {
		return nil
	}
	return &memberSurface{
		memberTokens: memberTokens, apiKeys: apiKeys, led: led,
		founder:      founder,
		floorDefault: floorDefault, invitesOf: invitesOf,
		maxMembers: maxMembers, onRedeem: onRedeem, log: log,
	}
}

func invitesOfOf(
	isurf *inviteSurface,
) func(context.Context, string) account.Invites {
	if isurf == nil {
		return nil
	}
	return isurf.badgesOf
}

func mountMemberRoutes(mux *http.ServeMux, s *memberSurface) {
	if s == nil {
		return
	}
	mux.Handle("POST /invite/{code}/redeem", s.redeemHandler())
	mux.Handle("GET /nodes", s.auth(s.nodeListHandler))
	mux.Handle("POST /nodes", s.auth(s.nodeMintHandler))
	mux.Handle("POST /nodes/{id}/revoke", s.auth(s.nodeRevokeHandler))
	mux.Handle("POST /account/address", s.auth(s.addressHandler))
	mux.Handle("POST /tokens", s.auth(s.tokenIssueHandler))
	mux.Handle("POST /tokens/revoke", s.auth(s.tokenRevokeHandler))
	mux.Handle("POST /members/{name}/tokens",
		s.founderAuth(s.memberTokenIssueHandler))
	mux.Handle("POST /members/{name}/tokens/revoke",
		s.founderAuth(s.memberTokenRevokeHandler))
	// The governance acts (#580): the five deliberative acts that
	// moved off guildhall's ledger one-shots — the same founder
	// gate, the same ledger methods, the assembly's reason verbatim.
	mux.Handle("POST /members/{name}/elevate",
		s.founderAuth(s.memberElevateHandler))
	mux.Handle("POST /members/{name}/opt-out",
		s.founderAuth(s.memberOptOutHandler))
	mux.Handle("POST /members/{name}/opt-in",
		s.founderAuth(s.memberOptInHandler))
	mux.Handle("POST /members/{name}/draw-cap",
		s.founderAuth(s.memberDrawCapHandler))
	mux.Handle("POST /gift", s.founderAuth(s.giftHandler))
	mux.Handle("GET /members", s.auth(s.memberListHandler))
	// The common box's depth (#582): the club's own account's number
	// on the member surface. Any member reads it, the way any member
	// reads the roster — the depth is the guild's shared number, not
	// a secret, but it is not for the street either.
	mux.Handle("GET /box", s.auth(s.boxHandler))
	mux.Handle("GET /account/tab", s.auth(s.tabHandler))
}

func (s *memberSurface) auth(
	next func(http.ResponseWriter, *http.Request, string),
) http.Handler {
	return bearerAuth(s.memberTokens, s.unauthorized, next)
}

func (s *memberSurface) unauthorized(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", `Bearer realm="guildhall"`)
	http.Error(w, "invalid or missing member token", http.StatusUnauthorized)
}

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
		cohort, err := s.inFoundingCohort(req.Context(), member)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if !cohort {
			http.Error(w,
				"the founding cohort alone may act here — the member token is "+
					"good, the act is not theirs",
				http.StatusForbidden)
			return
		}
		next(w, req, member)
	})
}

// isFounder reports whether member acts with the founder's
// prerogative: the --founder name, or the founding cohort's mark in
// the ledger. The delist (#504) asks it of a member the provenance
// table does not name as an entry's owner. A surface with no ledger
// knows only the name and answers false for everyone else.
func (s *memberSurface) isFounder(
	ctx context.Context, member string,
) (bool, error) {
	if s.founder != "" && member == s.founder {
		return true, nil
	}
	if s.led == nil {
		return false, nil
	}
	return s.inFoundingCohort(ctx, member)
}

// inFoundingCohort reads the ledger's mark: whether member is known
// at all, and elevated into the founding cohort.
func (s *memberSurface) inFoundingCohort(
	ctx context.Context, member string,
) (bool, error) {
	_, elevated, ok, err := s.led.MemberFacts(ctx, member)
	if err != nil {
		return false, err
	}
	return ok && elevated, nil
}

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

func (s *memberSurface) needLedger(w http.ResponseWriter) bool {
	if s.led != nil {
		return true
	}
	http.Error(w, "no ledger is open (--ledger names no store)",
		http.StatusServiceUnavailable)
	return false
}

func (s *memberSurface) needTokens(w http.ResponseWriter) bool {
	if s.apiKeys != nil {
		return true
	}
	http.Error(w, "no api-member-token store is open (--api-keys names no file)",
		http.StatusServiceUnavailable)
	return false
}

// maxJSONBody is the cap on every JSON request body the hall
// decodes (#455): one policy number, named once, so no handler
// carries its own literal.
const maxJSONBody = 1 << 16

// decodeBody decodes the request's one JSON object into v. msg is
// the 400's sentence: a route keeps its field-specific wording
// while the limit stays shared (#455).
func decodeBody(
	w http.ResponseWriter, req *http.Request, v any, msg string,
) bool {
	dec := json.NewDecoder(io.LimitReader(req.Body, maxJSONBody))
	if err := dec.Decode(v); err != nil {
		http.Error(w, msg, http.StatusBadRequest)
		return false
	}
	return true
}

// decodeOptionalBody is decodeBody with the empty body allowed:
// EOF decodes as no body, and the handler continues.
func decodeOptionalBody(
	w http.ResponseWriter, req *http.Request, v any, msg string,
) bool {
	dec := json.NewDecoder(io.LimitReader(req.Body, maxJSONBody))
	if err := dec.Decode(v); err != nil {
		if errors.Is(err, io.EOF) {
			return true
		}
		http.Error(w, msg, http.StatusBadRequest)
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
		inv, ok := s.liveRedeemable(req.Context(), w, req.PathValue("code"))
		if !ok {
			return
		}
		var body redeemBody
		if !decodeBody(w, req, &body, "the body is one JSON object") {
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
		if !s.capGate(req.Context(), w, name) {
			return
		}
		s.grantRedeemed(req.Context(), w, inv, name)
	})
}

func (s *memberSurface) capGate(
	ctx context.Context,
	w http.ResponseWriter,
	invitee string,
) bool {
	err := admitGate(ctx, s.led, s.maxMembers, invitee)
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

func (s *memberSurface) liveRedeemable(
	ctx context.Context,
	w http.ResponseWriter,
	code string,
) (*ledger.Invitation, bool) {
	if !invite.ValidCode(code) {
		http.Error(w, foyer.ErrInviteUnknown.Error(), http.StatusNotFound)
		return nil, false
	}
	inv, err := s.led.InvitationByCode(ctx, code)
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

func (s *memberSurface) grantRedeemed(
	ctx context.Context,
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
	if err := s.led.GrantRedeemed(
		ctx, inv.ID, name, hashHex, s.maxMembers,
	); err != nil {
		if errors.Is(err, ledger.ErrInvitationSpent) {
			http.Error(w,
				"this invitation was already used or has just expired — "+
					"a code grants exactly once",
				http.StatusConflict,
			)
			return
		}
		// The cap's backstop lost the race the pre-check could not
		// see: another redeem minted between the gate and this
		// transaction. The answer is the gate's own — the guild is
		// full, and the code stays live for when a slot opens.
		if errors.Is(err, ledger.ErrGuildFull) {
			http.Error(w, (&invite.GuildFull{Cap: s.maxMembers}).Error(),
				http.StatusConflict)
			return
		}
		s.log.Error("redeem failed to record the mint", "member", name,
			"invite", inv.ID, "err", err)
		http.Error(w, "the hall could not complete the redeem — try again",
			http.StatusInternalServerError)
		return
	}
	// The grant is committed; the hook runs off the reply
	// (#573). A nil hook is the flag's absence, not a fault.
	s.onRedeem.redeem(inv)
	writeJSON(w, http.StatusCreated, redeemReply{Member: name, Token: tok})
}

// ---------------------------------------------------------------- nodes

// ErrNodeQuotaSentence is the quota's client-facing shape: a
// fixed sentence, the store's own words never reaching the wire.
// The remedy it names is the real one: re-running attach adopts
// a standing identity (it never re-mints), and a fresh one needs a
// revoked slot — the member's own `guild nodes revoke` (#245) or,
// failing that, the founder's member disable.
const ErrNodeQuotaSentence = "this account holds its quota of " +
	"live node identities — re-running guild attach keeps a " +
	"standing identity instead of minting; a fresh one needs a " +
	"revoked slot: guild nodes revoke <node-id> kills one of " +
	"your machines, or the founder's member disable, which also " +
	"sweeps the member's tokens and keys"

// nodeMintBody is POST /nodes's optional shape: the identity the
// mint supersedes (#245). A re-mint over a standing identity names
// it here, and the mint transaction revokes it — a re-attach
// leaves one live row, not two. Absent (the ordinary fresh
// machine), nothing is revoked.
type nodeMintBody struct {
	Replaces string `json:"replaces"`
}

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
	var body nodeMintBody
	if !decodeOptionalBody(w, req, &body, "the body is one JSON object") {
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
	if err := nt.MintBound(req.Context(), nodeID, token, member,
		strings.TrimSpace(body.Replaces)); err != nil {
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
	writeJSON(w, http.StatusCreated, map[string]string{
		"member": member, "node_id": nodeID, "token": token,
	})
}

// nodeEntry is one live node identity as GET /nodes carries it
// (#245): the id, the issued stamp, and the last-seen when the
// registry knows one. No credential material rides the read.
type nodeEntry struct {
	NodeID   string `json:"node_id"`
	Issued   string `json:"issued"`
	LastSeen string `json:"last_seen,omitempty"`
}

// nodeListReply is GET /nodes's whole answer (#245): the caller's
// live node identities, how many, and the quota's cap — the
// member's visibility into which machines hold identities against
// their account and how close they sit to the cap.
type nodeListReply struct {
	Member string      `json:"member"`
	Nodes  []nodeEntry `json:"nodes"`
	Quota  int         `json:"quota"`
}

func (s *memberSurface) nodeListHandler(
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
	infos, err := credstore.NewNodeTokens(s.led).ListForMember(
		req.Context(), member,
	)
	if err != nil {
		s.log.Error("node list failed", "member", member, "err", err)
		http.Error(w, "the list failed — try again",
			http.StatusInternalServerError)
		return
	}
	nodes := make([]nodeEntry, 0, len(infos))
	for _, i := range infos {
		nodes = append(nodes, nodeEntry{
			NodeID: i.NodeID, Issued: i.Issued, LastSeen: i.LastSeen,
		})
	}
	writeJSON(w, http.StatusOK, nodeListReply{
		Member: member, Nodes: nodes,
		Quota: credstore.MaxNodeTokensPerMember,
	})
}

func (s *memberSurface) nodeRevokeHandler(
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
	id := strings.TrimSpace(req.PathValue("id"))
	if id == "" {
		http.Error(w, "the revoke needs a node id", http.StatusBadRequest)
		return
	}
	nt := credstore.NewNodeTokens(s.led)
	// The ownership check first, so a race and a stranger's node
	// stay apart the way the api-key revoke keeps them: the lookup
	// answers who owns the id (or that it is nobody's), and the
	// owner-scoped delete does the killing. A store fault is not
	// "not yours" either: the 404 would claim the account does not
	// hold a node that may still be bound, so the fault answers
	// 500 with the fixed sentence and the truth goes to the log
	// (#412).
	_, owner, ok, err := nt.Lookup(req.Context(), id)
	if err != nil {
		s.log.Error("node revoke lookup failed",
			"member", member, "node", id, "err", err)
		http.Error(w, "the revoke failed — try again",
			http.StatusInternalServerError)
		return
	}
	if !ok || owner != member {
		http.Error(w, "no such node on your account", http.StatusNotFound)
		return
	}
	gone, err := nt.RevokeOwned(req.Context(), id, member)
	if err != nil {
		s.log.Error("node revoke failed",
			"member", member, "node", id, "err", err)
		http.Error(w, "the revoke failed — try again",
			http.StatusInternalServerError)
		return
	}
	if !gone {
		// The only way past the ownership check is a concurrent
		// revoke deleting it first — the caller's goal is already
		// met, so the answer is the same success. Gone is gone,
		// whoever said it first.
		s.log.Info("node revoke raced a concurrent revoke; answering "+
			"the same success", "member", member, "node", id)
	}
	writeJSON(w, http.StatusOK,
		map[string]string{"status": "revoked", "node_id": id})
}

// ---------------------------------------------------------------- address

// addressBody is POST /account/address's shape: the new mailbox.
type addressBody struct {
	Address string `json:"address"`
}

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
	if !decodeBody(w, req, &body, "the body is one JSON object") {
		return
	}
	addr := strings.TrimSpace(body.Address)
	if !invite.ValidEmail(addr) {
		http.Error(w, "that is not an address — one @, no spaces, "+
			"both halves present", http.StatusBadRequest)
		return
	}
	if err := s.led.EnsureMember(req.Context(), member); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if err := s.led.RecordAddress(req.Context(), member, addr); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK,
		map[string]string{"member": member, "address": addr})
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

// tabProposal is one proposal record as the tab carries it: the
// draft's declared facts and the decision's state.
type tabProposal struct {
	ID          int64  `json:"id"`
	Model       string `json:"model"`
	Quant       string `json:"quant"`
	Context     int    `json:"context"`
	Params      int    `json:"params"`
	VRAMTotalMB int    `json:"vram_total_mb"`
	Status      string `json:"status"`
	Reason      string `json:"reason,omitempty"`
	ProposedAt  string `json:"proposed_at"`
	DecidedAt   string `json:"decided_at,omitempty"`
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

func (s *memberSurface) badgesFor(
	ctx context.Context, member string,
) *account.Invites {
	if s.invitesOf == nil {
		return nil
	}
	if b := s.invitesOf(ctx, member); b != (account.Invites{}) {
		return &b
	}
	return nil
}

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
	if err := s.led.EnsureMember(req.Context(), member); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	bal, err := s.led.Balance(req.Context(), member)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	floor := s.floorDefault
	if f, ok, err := s.led.Floor(req.Context(), member); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	} else if ok {
		floor = f
	}
	earn, err := s.led.Earnings(req.Context(), member)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	// The mailbox on file (#128): the page's address line in
	// machine shape — the latest change, else the attestation, else
	// absent (omitempty).
	addr, _, aerr := s.led.AddressOf(req.Context(), member)
	if aerr != nil {
		http.Error(w, aerr.Error(), http.StatusInternalServerError)
		return
	}
	rows, err := s.led.EntriesFor(req.Context(), member, 0)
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
	props, err := s.led.ProposalsFor(req.Context(), member)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	proposals := make([]tabProposal, 0, len(props))
	for _, p := range props {
		proposals = append(proposals, tabProposal{
			ID: p.ID, Model: p.Model, Quant: p.Quant,
			Context: p.Context, Params: p.Params,
			VRAMTotalMB: p.VRAMTotalMB, Status: p.Status,
			Reason: p.Reason, ProposedAt: p.ProposedAt,
			DecidedAt: p.DecidedAt,
		})
	}
	events, err := s.led.Events(req.Context(), member)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	evs := make([]tabEvent, 0, len(events))
	for _, e := range events {
		evs = append(evs, tabEvent{TS: e.TS, Kind: e.Kind, Detail: e.Detail})
	}
	badges := s.badgesFor(req.Context(), member)
	writeJSON(w, http.StatusOK, tabReply{
		Member: member, Balance: bal, Floor: floor, Earnings: earn,
		Address:     addr,
		Invitations: badges,
		Entries:     entries, Proposals: proposals, Events: evs,
	})
}
