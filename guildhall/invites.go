package main

// The invitation surface (#117): the routes the members' CLI
// drives, wired from the flags and the pieces runServer already
// holds. The ledger owns the attestation rows and their guarded
// lifecycle; internal/invite owns the rulebook; this file is the
// seam — auth, the standing and tenure facts from the ledger, the
// mint, and the mail. Grants are self-executing: no founder gate,
// but every grant lands as an attestation the founder reads at GET
// /invitations.

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/mcdonc/inferguild/internal/account"
	"github.com/mcdonc/inferguild/internal/foyer"
	"github.com/mcdonc/inferguild/internal/invite"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/mail"
	"github.com/mcdonc/inferguild/internal/membertoken"
	"github.com/spf13/pflag"
)

// inviteCfg is the resolved invitation flags — the four tenure
// limits, the member cap (#280), the founder's name, and the mail
// relay. main validates the flag values; runServer wires the
// surface from them.
type inviteCfg struct {
	sponsorPct   float64
	cosignerPct  float64
	sponsorWait  time.Duration
	cosignerWait time.Duration
	maxMembers   int
	founder      string
	smtpAddr     string
	smtpFrom     string
}

// validate refuses the limits no guild can mean and a sender
// named without its relay. A relay named without its sender is no
// refusal: the relay is the hall's shared transport, so it may
// stand for the founder's notices alone (#121) — invite mail then
// degrades to hand-delivery, loudly (inviteWiringOf's boot
// warning, deliver's per-mint line). The rulebook owns the limits'
// arithmetic; the flags must only be in its vocabulary.
func (c *inviteCfg) validate() error {
	l := invite.Limits{
		SponsorPct:      c.sponsorPct,
		CosignerPct:     c.cosignerPct,
		SponsorMaxWait:  c.sponsorWait,
		CosignerMaxWait: c.cosignerWait,
		MaxMembers:      c.maxMembers,
	}
	if err := l.Validate(); err != nil {
		return err
	}
	if c.smtpFrom != "" && c.smtpAddr == "" {
		return fmt.Errorf(
			"--smtp-from is set but --smtp-addr is empty — the sender " +
				"names no relay; set --smtp-addr or drop --smtp-from",
		)
	}
	return nil
}

// limits is the rulebook's view of the flags.
func (c *inviteCfg) limits() invite.Limits {
	return invite.Limits{
		SponsorPct:      c.sponsorPct,
		CosignerPct:     c.cosignerPct,
		SponsorMaxWait:  c.sponsorWait,
		CosignerMaxWait: c.cosignerWait,
		MaxMembers:      c.maxMembers,
	}
}

// senderOf builds the mint's transport: an SMTP sender when the
// flags name both relay and sender, nil when not — a hall with no
// relay, or a relay with no From, degrades to hand-delivery by
// design, and the mint logs the fact instead of pretending a mail
// went out. A relay with no sender is the valid shape since #121:
// the transport is shared, and the founder's notices supply their
// own From.
func senderOf(c *inviteCfg) mail.Sender {
	if c.smtpAddr == "" || c.smtpFrom == "" {
		return nil
	}
	return &mail.SMTP{Addr: c.smtpAddr, From: c.smtpFrom}
}

// addInviteFlags declares #117's flags on the daemon's flag set
// and returns the resolved values: the four limits, the member cap
// (#280), the founder's name, and the mail relay. Defaults are the
// issue's sane ones — 10% and 50% of guild lifetime, capped at 90d
// and 180d, and no member cap.
func addInviteFlags(fs *pflag.FlagSet) *inviteCfg {
	c := &inviteCfg{}
	fs.Float64Var(
		&c.sponsorPct, "invite-since", 10,
		"percent of guild lifetime a member needs to draft an invitation "+
			"(#117; the percentage governs a young guild)",
	)
	fs.Float64Var(
		&c.cosignerPct, "cosign-since", 50,
		"percent of guild lifetime a member needs to cosign one (#117)",
	)
	fs.DurationVar(
		&c.sponsorWait, "invite-max-wait", 90*24*time.Hour,
		"high-water cap on the sponsor's tenure requirement (#117; the cap "+
			"governs an old guild — no member ever waits longer; 0 disables)",
	)
	fs.DurationVar(
		&c.cosignerWait, "cosign-max-wait", 180*24*time.Hour,
		"high-water cap on the cosigner's tenure requirement (#117; "+
			"0 disables the cap)",
	)
	fs.IntVar(
		&c.maxMembers, "max-members", 0,
		"the most enabled members the guild holds: at the cap no new "+
			"draft is offered and live codes refuse at redemption (#280); "+
			"a disabled member frees a slot; 0 means no cap",
	)
	fs.StringVar(
		&c.founder, "founder", "",
		"the member name acting with the founder's prerogative (#117): their "+
			"drafts self-execute, their invitations need no cosign, and "+
			"invite list reads the whole attestation chain",
	)
	fs.StringVar(
		&c.smtpAddr, "smtp-addr", "",
		"host:port of the SMTP relay the hall's mail sends through (invite "+
			"mail needs --smtp-from beside it — without one, mints fall back "+
			"to hand-delivery; the founder notices #121 sends over the same "+
			"relay From the --notify-email address)",
	)
	fs.StringVar(
		&c.smtpFrom, "smtp-from", "",
		"the address the invite mail is sent from (required with "+
			"--smtp-addr)",
	)
	return c
}

// memberFacts is the handlers' shared fact read: the member must
// exist in the ledger (EnsureMember first — a ghost is a 500, not
// a zero-tenure pass), then the rulebook's facts about them.
func (s *inviteSurface) memberFacts(
	w http.ResponseWriter,
	name string,
) (invite.Member, bool) {
	if err := s.led.EnsureMember(name); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return invite.Member{}, false
	}
	facts, err := s.factsOf(name)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return invite.Member{}, false
	}
	return facts, true
}

// ruleFrame is the handlers' shared frame read: the ledger's
// genesis is the tenure origin, and a store without one is a 500.
func (s *inviteSurface) ruleFrame(w http.ResponseWriter) (invite.Guild, bool) {
	frame, err := s.frame()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return invite.Guild{}, false
	}
	return frame, true
}

// inviteWiringOf builds the invitation surface (#117) from the
// boot state: mounted when a ledger and a member-token store are both open
// — the rows ride the ledger, auth rides the member tokens — nil
// when either is missing (the shapes that mint no invitations).
func inviteWiringOf(
	cfg serverCfg,
	memberTokens membertoken.Store,
	led *ledger.Store,
	base string,
	log *slog.Logger,
) *inviteSurface {
	if led == nil || memberTokens == nil {
		return nil
	}
	// The shared-relay posture (#121): a relay may stand for the
	// founder's notices alone, so a missing --smtp-from is no boot
	// refusal — but the operator must hear why invite mail will
	// not send, and the founder-notices aside is only true when
	// founder mail is on.
	if cfg.inv.smtpAddr != "" && cfg.inv.smtpFrom == "" {
		aside := ""
		if cfg.notify.email != "" {
			aside = " (the founder notices #121 send over the same " +
				"relay with their own From)"
		}
		log.Warn(
			"invite mail is off: --smtp-addr names a relay but --smtp-from " +
				"names no sender, so mints log hand-delivery at every mint" + aside,
		)
	}
	mailOff := "--smtp-addr"
	if cfg.inv.smtpAddr != "" {
		mailOff = "--smtp-from"
	}
	return &inviteSurface{
		memberTokens: memberTokens, led: led, base: base, guild: cfg.guildName,
		limits: cfg.inv.limits(), founder: cfg.inv.founder,
		sender: senderOf(&cfg.inv), mailOff: mailOff, log: log,
		floorDefault: cfg.floor,
	}
}

// inviteLookupOf is the confirm page's seam (#117): a minted,
// unspent, unexpired code resolves to its attestation; everything
// else is the one unknown answer, and a dead expiry is the honest
// expired one. led nil (no ledger) yields nil — the route is not
// mounted at all.
func inviteLookupOf(
	led *ledger.Store,
) func(string) (foyer.InviteView, error) {
	if led == nil {
		return nil
	}
	return func(code string) (foyer.InviteView, error) {
		inv, err := led.InvitationByCode(code)
		if err != nil {
			return foyer.InviteView{}, err
		}
		if inv == nil || inv.Status != ledger.StatusMinted ||
			inv.GrantedAt != "" {
			return foyer.InviteView{}, foyer.ErrInviteUnknown
		}
		expires, perr := time.Parse(time.RFC3339Nano, inv.Expires)
		if perr != nil {
			return foyer.InviteView{}, foyer.ErrInviteUnknown
		}
		if !time.Now().Before(expires) {
			return foyer.InviteView{}, foyer.ErrInviteExpired
		}
		return foyer.InviteView{
			Invitee: inv.Invitee, Email: inv.Email,
			Sponsor: inv.Sponsor, Cosigner: inv.Cosigner,
			Reason:  inv.Reason,
			Expires: expires.UTC().Format("2 January 2006"),
		}, nil
	}
}

// inviteNote is the boot block's invitation line (#117): the
// limits in force, the member cap (#280), the founder, and the
// mail posture — reported at boot, as the issue asks, so the
// operator reads the guild's vetting rule without opening the
// ledger.
func inviteNote(c inviteCfg, mounted bool) string {
	if !mounted {
		return ""
	}
	mailWord := "off (hand-delivery)"
	if c.smtpAddr != "" && c.smtpFrom != "" {
		mailWord = "via " + c.smtpAddr
	}
	founder := c.founder
	if founder == "" {
		founder = "none set"
	}
	memberCap := "off"
	if c.maxMembers > 0 {
		memberCap = strconv.Itoa(c.maxMembers)
	}
	return "invitations: sponsor " + strconv.FormatFloat(
		c.sponsorPct, 'g', -1, 64,
	) + "% or " + humanWait(c.sponsorWait) + ", cosign " +
		strconv.FormatFloat(c.cosignerPct, 'g', -1, 64) + "% or " +
		humanWait(c.cosignerWait) + ", member cap " + memberCap +
		", founder " + founder + ", mail " + mailWord
}

// humanWait renders a cap for the boot block: whole days when the
// span is days, Go's shape otherwise.
func humanWait(d time.Duration) string {
	if d > 0 && d%(24*time.Hour) == 0 {
		return strconv.Itoa(int(d/(24*time.Hour))) + "d"
	}
	return d.String()
}

// inviteSurface is the invitation API's dependencies, wired once at
// boot. The surface mounts when a ledger and a member-token store are both
// open: auth rides the member tokens, the rows ride the ledger, and
// either missing means the guild mints no invitations.
type inviteSurface struct {
	memberTokens membertoken.Store
	led          *ledger.Store
	base         string // the hall's advertised origin (the link base)
	guild        string
	limits       invite.Limits
	founder      string
	sender       mail.Sender // nil = mail off, hand-delivery
	// mailOff is the flag whose absence turned mail off — the hint
	// the per-mint warning carries. inviteWiringOf always sets it:
	// --smtp-addr when no relay is named, --smtp-from when a relay
	// stands without a sender (#121). A zero value would render the
	// warning flagless, so construction sites must not skip it.
	mailOff string
	log     *slog.Logger
	// floorDefault is the assembly's floor for members without a
	// floors row — the number standing is judged against.
	floorDefault int64
}

// frame builds the rulebook's fixed frame for one decision: the
// founder, the ledger's genesis (the tenure origin), now, and the
// limits.
func (s *inviteSurface) frame() (invite.Guild, error) {
	g, err := s.led.Genesis()
	if err != nil {
		return invite.Guild{}, err
	}
	return invite.Guild{
		Founder: s.founder,
		Genesis: g,
		Now:     time.Now(),
		Limits:  s.limits,
	}, nil
}

// factsOf reads one member's rulebook facts from the ledger: the
// join time, the elevation mark, and standing — balance not past
// the floor in force (the member's row, else the guildhall
// default), the same resolution the relay's floor gate applies.
func (s *inviteSurface) factsOf(name string) (invite.Member, error) {
	m := invite.Member{Name: name, GoodStanding: true}
	joined, elevated, ok, err := s.led.MemberFacts(name)
	if err != nil {
		return m, err
	}
	if !ok {
		// A member with no ledger row yet — EnsureMember first is
		// the caller's job; a ghost is a refusal, not a zero-tenure
		// pass.
		return m, fmt.Errorf("invite: %s is not a member of the ledger", name)
	}
	m.Joined, m.Elevated = joined, elevated
	bal, err := s.led.Balance(name)
	if err != nil {
		return m, err
	}
	floor := s.floorDefault
	if f, ok, err := s.led.Floor(name); err != nil {
		return m, err
	} else if ok {
		floor = f
	}
	m.GoodStanding = bal >= floor
	return m, nil
}

// mountInvitationRoutes registers the members' invitation API on
// the guildhall's mux. Called only when a ledger and a member-token store
// are both open — the auth and the rows must both exist.
func mountInvitationRoutes(mux *http.ServeMux, s *inviteSurface) {
	mux.Handle("POST /invitations", s.auth(s.draftHandler))
	mux.Handle("POST /invitations/{id}/cosign", s.auth(s.cosignHandler))
	mux.Handle("GET /invitations", s.auth(s.listHandler))
	mux.Handle("GET /invitations/pending", s.auth(s.pendingHandler))
	mux.Handle("GET /invitations/{id}", s.auth(s.getHandler))
}

// auth is the member-token gate, byte-identical in shape to the
// member surfaces' (#53, #157): one Bearer header, one fixed 401,
// no oracle.
func (s *inviteSurface) auth(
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

func (s *inviteSurface) unauthorized(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", `Bearer realm="guildhall"`)
	http.Error(w, "invalid or missing member token", http.StatusUnauthorized)
}

// draftBody is the draft's JSON shape: the invitee identity and the
// reason the invitee and the founder will both read.
type draftBody struct {
	Invitee string `json:"invitee"`
	Email   string `json:"email"`
	Reason  string `json:"reason"`
}

// draftHandler serves POST /invitations. A member in standing with
// the tenure writes the attestation; the founder's draft
// self-executes — the code mints at once and the mail goes out.
// Everyone else's draft sits at drafted until a distinct member
// cosigns.
func (s *inviteSurface) draftHandler(
	w http.ResponseWriter,
	req *http.Request,
	member string,
) {
	if req.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	var body draftBody
	if err := json.NewDecoder(io.LimitReader(req.Body, 1<<16)).
		Decode(&body); err != nil {
		http.Error(w, "the draft is one JSON object: invitee, email, "+
			"reason", http.StatusBadRequest)
		return
	}
	body.Invitee = strings.TrimSpace(body.Invitee)
	body.Email = strings.TrimSpace(body.Email)
	body.Reason = strings.TrimSpace(body.Reason)
	if body.Invitee == "" || body.Email == "" || body.Reason == "" {
		http.Error(w, "a draft needs invitee, email, and reason",
			http.StatusBadRequest)
		return
	}
	if !invite.ValidEmail(body.Email) {
		http.Error(w, "the draft's email is not an address",
			http.StatusBadRequest)
		return
	}
	if err := s.led.EnsureMember(member); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	frame, err := s.frame()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if !s.draftGate(w, frame, member) {
		return
	}
	if invite.SelfExecutes(s.founder, member) {
		code, err := invite.NewCode()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		inv, err := s.led.SelfExecuteInvitation(
			body.Invitee, body.Email, body.Reason, s.founder, code,
			time.Now().Add(invite.CodeTTL),
		)
		if err != nil {
			serveDraftError(w, err)
			return
		}
		s.deliver(inv)
		s.serveAttestation(w, http.StatusCreated, inv)
		return
	}
	inv, err := s.led.DraftInvitation(
		body.Invitee, body.Email, body.Reason, member,
	)
	if err != nil {
		serveDraftError(w, err)
		return
	}
	s.serveAttestation(w, http.StatusCreated, inv)
}

// serveDraftError writes a draft or self-execute refusal: the club's
// account is not an invitee (#264), a 400 with the store's own
// sentence; anything else reads as a fault and is a 500.
func serveDraftError(w http.ResponseWriter, err error) {
	if errors.Is(err, ledger.ErrSystemMember) {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	http.Error(w, err.Error(), http.StatusInternalServerError)
}

// cosignHandler serves POST /invitations/{id}/cosign: the second
// signature, then the mint. The gates run in the rulebook's order —
// the invitation must be a draft, the cosigner must not be the
// sponsor, the cosigner must hold tenure and standing — and only
// then does the code exist and the mail go out.
func (s *inviteSurface) cosignHandler(
	w http.ResponseWriter,
	req *http.Request,
	member string,
) {
	if req.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	id, ok := invitationID(w, req)
	if !ok {
		return
	}
	signed, ok := s.authorizeCosigner(w, member, id)
	if !ok {
		return
	}
	minted, ok := s.mintSigned(w, signed)
	if !ok {
		return
	}
	s.deliver(minted)
	s.serveAttestation(w, http.StatusOK, minted)
}

// invitationID parses the path's {id}; a shapeless id is a 400.
func invitationID(
	w http.ResponseWriter,
	req *http.Request,
) (int64, bool) {
	id, err := strconv.ParseInt(req.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		http.Error(w, "the invitation id is a number", http.StatusBadRequest)
		return 0, false
	}
	return id, true
}

// authorizeCosigner runs the cosign gate: the invitation must be
// an open draft, the cosigner must not be the sponsor, and the
// rulebook's answer for this member must grant. Every refusal
// writes its own response; ok false means stop.
func (s *inviteSurface) authorizeCosigner(
	w http.ResponseWriter,
	member string,
	id int64,
) (*ledger.Invitation, bool) {
	inv, err := s.led.Invitation(id)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return nil, false
	}
	if inv == nil {
		http.Error(w, "no such invitation", http.StatusNotFound)
		return nil, false
	}
	if err := invite.DistinctCosigner(inv.Sponsor, member); err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return nil, false
	}
	facts, ok := s.memberFacts(w, member)
	if !ok {
		return nil, false
	}
	frame, ok := s.ruleFrame(w)
	if !ok {
		return nil, false
	}
	if err := invite.MayCosign(frame, facts); err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return nil, false
	}
	signed, err := s.led.CosignInvitation(id, member)
	if err != nil {
		if errors.Is(err, ledger.ErrNotDraftable) {
			http.Error(
				w,
				"the invitation is past the draft stage — it already has "+
					"its two signatures",
				http.StatusConflict,
			)
			return nil, false
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return nil, false
	}
	return signed, true
}

// mintSigned mints the freshly signed row: the code is minted, the
// expiry stamped, and the gate in the store refuses anything but a
// signed, code-less row.
func (s *inviteSurface) mintSigned(
	w http.ResponseWriter,
	signed *ledger.Invitation,
) (*ledger.Invitation, bool) {
	code, err := invite.NewCode()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return nil, false
	}
	minted, err := s.led.MintInvitation(
		signed.ID, code, time.Now().Add(invite.CodeTTL),
	)
	if err != nil {
		if errors.Is(err, ledger.ErrNotSignable) {
			http.Error(w, err.Error(), http.StatusConflict)
			return nil, false
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return nil, false
	}
	return minted, true
}

// deliver sends the invite mail for a minted invitation. Mail off
// is the designed degradation: the code stays minted, single-use,
// and retrievable, and the log says the sponsor must hand it over.
// A configured relay that fails is the loudness the issue demands —
// an error line, and the mint stands.
func (s *inviteSurface) deliver(inv *ledger.Invitation) {
	if inv.Status != ledger.StatusMinted {
		return
	}
	if s.sender == nil {
		s.log.Warn(
			"invite minted but mail is off: "+s.mailOff+" is unset — "+
				"the code waits for hand-delivery at GET /invitations/"+fmt.Sprint(inv.ID),
			"invite", inv.ID, "sponsor", inv.Sponsor,
		)
		return
	}
	subject, body := invite.Mail(
		s.guild, inv.Invitee, inv.Sponsor, inv.Cosigner, inv.Reason,
		s.signupURL(inv.Code),
		s.recipeURL(),
		expiresOf(inv),
	)
	if err := s.sender.Send(inv.Email, subject, body); err != nil {
		s.log.Error(
			"invite mail failed — the code stays minted and retrievable; "+
				"hand-deliver it to the invitee",
			"invite", inv.ID, "to", inv.Email, "err", err,
		)
		return
	}
	s.log.Info(
		"invite mailed", "invite", inv.ID, "to", inv.Email,
		"sponsor", inv.Sponsor,
	)
}

// signupURL is the mail's link: the hall's advertised origin plus
// the signup page (#120) — rules, form, the token shown once. The
// attestation read stays one link away (the signup page's
// /invite/ twin), but the mail sends the invitee to the page that
// can mint.
func (s *inviteSurface) signupURL(code string) string {
	return strings.TrimRight(s.base, "/") + "/signup/" + code
}

// recipeURL is the agent recipe the mail points at (#148): the
// hall's own /guild-recipe, which the release channel serves
// stamped with the guild it deploys. An empty base (a dev hall
// that advertises no origin) yields an empty URL, and the mail
// ships without the agent block — the manual path in JOINING.md
// still applies.
func (s *inviteSurface) recipeURL() string {
	if s.base == "" {
		return ""
	}
	return strings.TrimRight(s.base, "/") + "/guild-recipe"
}

// listHandler serves GET /invitations: the founder reads the whole
// attestation chain (the issue's visibility promise); a member
// reads the invitations they stand behind.
func (s *inviteSurface) listHandler(
	w http.ResponseWriter,
	req *http.Request,
	member string,
) {
	if req.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}
	var (
		inv []ledger.Invitation
		err error
	)
	if member == s.founder && s.founder != "" {
		inv, err = s.led.Invitations()
	} else {
		inv, err = s.led.InvitationsFor(member)
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	out := make([]attestation, 0, len(inv))
	for i := range inv {
		out = append(out, newAttestation(&inv[i], s))
	}
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(out)
}

// pendingHandler serves GET /invitations/pending: the queue of
// drafts awaiting a cosign (#321). Every authenticated member reads
// it — visibility is not eligibility — and each entry carries its
// attestation id, so a member can read the queue and run
// `guild invite cosign <id>` without the sponsor announcing it.
// The full attestation answers: a member who cosigns sees the whole
// row anyway, and a reduced shape would push members back to
// asking the sponsor for the reason. An empty queue answers [].
func (s *inviteSurface) pendingHandler(
	w http.ResponseWriter,
	req *http.Request,
	member string,
) {
	if req.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}
	inv, err := s.led.PendingInvitations()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	out := make([]attestation, 0, len(inv))
	for i := range inv {
		out = append(out, newAttestation(&inv[i], s))
	}
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(out)
}

// getHandler serves GET /invitations/{id}: one attestation, visible
// to the founder and the two members whose signatures it carries —
// nobody else, and with no difference between unknown and
// unseen (no oracle).
func (s *inviteSurface) getHandler(
	w http.ResponseWriter,
	req *http.Request,
	member string,
) {
	if req.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}
	id, ok := invitationID(w, req)
	if !ok {
		return
	}
	inv, err := s.led.Invitation(id)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if inv == nil || !s.maySee(member, inv) {
		http.Error(w, "no such invitation", http.StatusNotFound)
		return
	}
	s.serveAttestation(w, http.StatusOK, inv)
}

// maySee answers who can read one attestation: the founder, the
// sponsor, or the cosigner.
func (s *inviteSurface) maySee(
	member string,
	inv *ledger.Invitation,
) bool {
	if s.founder != "" && member == s.founder {
		return true
	}
	return member == inv.Sponsor || member == inv.Cosigner
}

// attestation is the wire shape of one invitation row: the
// attested fields verbatim, the code present only once minted, the
// signup URL beside it — the sponsor's hand-off tool — and, once
// granted, the minted token's fingerprint: the accepted account is
// answerable down to the token (#120).
type attestation struct {
	ID         int64  `json:"id"`
	Invitee    string `json:"invitee"`
	Email      string `json:"email"`
	Reason     string `json:"reason"`
	Sponsor    string `json:"sponsor"`
	Cosigner   string `json:"cosigner,omitempty"`
	Status     string `json:"status"`
	Code       string `json:"code,omitempty"`
	SignupURL  string `json:"signup_url,omitempty"`
	Expires    string `json:"expires,omitempty"`
	Granted    bool   `json:"granted"`
	TokenHash  string `json:"token_hash,omitempty"`
	DraftedAt  string `json:"drafted_at"`
	CosignedAt string `json:"cosigned_at,omitempty"`
	MintedAt   string `json:"minted_at,omitempty"`
}

// newAttestation maps a row to its wire shape.
func newAttestation(inv *ledger.Invitation, s *inviteSurface) attestation {
	a := attestation{
		ID: inv.ID, Invitee: inv.Invitee, Email: inv.Email,
		Reason: inv.Reason, Sponsor: inv.Sponsor, Cosigner: inv.Cosigner,
		Status: inv.Status, Code: inv.Code, Expires: inv.Expires,
		Granted: inv.GrantedAt != "", TokenHash: inv.TokenHash,
		DraftedAt:  inv.DraftedAt,
		CosignedAt: inv.CosignedAt, MintedAt: inv.MintedAt,
	}
	if inv.Code != "" {
		a.SignupURL = s.signupURL(inv.Code)
	}
	return a
}

func (s *inviteSurface) serveAttestation(
	w http.ResponseWriter,
	status int,
	inv *ledger.Invitation,
) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(newAttestation(inv, s))
}

// expiresOf parses a minted row's expiry for the mail's human
// date. The mint always stamps a parseable expiry, so the zero
// value answers only a corrupted row — and the store's own gate
// would have refused that grant long before the mail.
func expiresOf(inv *ledger.Invitation) time.Time {
	t, err := time.Parse(time.RFC3339Nano, inv.Expires)
	if err != nil {
		return time.Time{}
	}
	return t
}

// badgesOf is the tab's eligibility seam (#158 moved it off the
// page): the rulebook
// two answers for one member, each no carrying its reason. A
// member missing from the ledger (the ledgerless dev shapes seed
// memberTokens before rows) gets honest nos with that as the reason.
func (s *inviteSurface) badgesOf(member string) account.Invites {
	frame, err := s.frame()
	if err != nil {
		return refuseAll("the ledger has no genesis (" + err.Error() + ")")
	}
	facts, err := s.factsOf(member)
	if err != nil {
		return refuseAll(err.Error())
	}
	var b account.Invites
	// The cap rides the invite badge (#280): a full guild offers
	// no draft to anyone, the founder included, and the badge
	// says the same word the API would. The cosign badge is
	// untouched — cosigning an existing draft may proceed, and the
	// redemption backstop catches overflow.
	members, err := s.led.MemberCount()
	if err != nil {
		return refuseAll(err.Error())
	}
	if err := invite.MayAdmit(frame, members); err != nil {
		b.NotInvite = err.Error()
	} else if err := invite.MayDraft(frame, facts); err != nil {
		b.NotInvite = err.Error()
	} else {
		b.CanInvite = true
	}
	if err := invite.MayCosign(frame, facts); err != nil {
		b.NotCosign = err.Error()
	} else {
		b.CanCosign = true
	}
	return b
}

// refuseAll is the badges' failure shape: both nos, one reason.
func refuseAll(why string) account.Invites {
	return account.Invites{NotInvite: why, NotCosign: why}
}

// signupOf is the signup page's mint seam (#120): the redemption
// route's mechanics answering the foyer's error kinds, so the
// browser form and the JSON redeem run one gate, one grant, and one
// token mint. The name must be the attested invitee. The mint is
// one transaction (#232): the member row, the token's hash, and
// the grant row ride together, so a lost once-gate leaves nothing
// to undo and the loser answers ErrInviteSpent with nothing in
// hand. nil (no ledger or no member-token store) mounts no signup route.
func signupOf(
	s *inviteSurface,
) func(string, string) (foyer.SignupGrant, error) {
	if s == nil {
		return nil
	}
	return func(code, name string) (foyer.SignupGrant, error) {
		if !inviteCodeShapeOK(code) {
			return foyer.SignupGrant{}, foyer.ErrInviteUnknown
		}
		inv, err := s.led.InvitationByCode(code)
		if err != nil {
			return foyer.SignupGrant{}, s.broken(err, "resolve", code)
		}
		if inv == nil || inv.Status != ledger.StatusMinted ||
			inv.GrantedAt != "" {
			return foyer.SignupGrant{}, foyer.ErrInviteUnknown
		}
		expires, perr := time.Parse(time.RFC3339Nano, inv.Expires)
		if perr != nil {
			// A corrupt row reads as unknown — the confirm lookup's
			// answer for the same bytes, so the two readers agree.
			return foyer.SignupGrant{}, foyer.ErrInviteUnknown
		}
		if !time.Now().Before(expires) {
			return foyer.SignupGrant{}, foyer.ErrInviteExpired
		}
		if name != inv.Invitee {
			return foyer.SignupGrant{}, &foyer.NameMismatch{
				Attested: inv.Invitee,
			}
		}
		// The cap's backstop (#280): the mint grows the guild for
		// a new or disabled invitee, and a growth at the cap is
		// refused — the code stays live for when a slot opens.
		if err := admitGate(s.led, s.limits.MaxMembers, name); err != nil {
			var full *invite.GuildFull
			if errors.As(err, &full) {
				return foyer.SignupGrant{}, foyer.ErrGuildFull
			}
			return foyer.SignupGrant{}, s.broken(err, "admit", name)
		}
		tok, hashHex, err := membertoken.Mint(name)
		if err != nil {
			return foyer.SignupGrant{}, s.broken(err, "mint the token for", name)
		}
		if err := s.led.GrantRedeemed(inv.ID, name, hashHex); err != nil {
			if errors.Is(err, ledger.ErrInvitationSpent) {
				// The once-gate refused at write time — the race
				// lost, or the code died between the check and the
				// grant. The transaction rolled back, so the loser
				// leaves with nothing: no member row, no token hash.
				return foyer.SignupGrant{}, foyer.ErrInviteSpent
			}
			return foyer.SignupGrant{}, s.broken(err, "grant", code)
		}
		return foyer.SignupGrant{Member: name, Token: tok}, nil
	}
}

// broken is the seam's store-failure answer: the truth goes to the
// log, the client gets the fixed sentence — a wrapped error's text
// carries absolute paths, and the signup page's whole audience is
// unauthenticated.
func (s *inviteSurface) broken(err error, what, subject string) error {
	s.log.Error(
		"signup failed on the hall's side — the client got the fixed refusal",
		"what", what, "subject", subject, "err", err,
	)
	return fmt.Errorf("signup: %w", foyer.ErrInviteBroken)
}
