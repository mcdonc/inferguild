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
	"context"
	"errors"
	"fmt"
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
	"github.com/mcdonc/inferguild/internal/release"
	"github.com/spf13/pflag"
)

// inviteCfg is the resolved invitation flags — the four tenure
// limits, the member cap (#280), the founder's name, the mail
// relay, and the on-redeem hook's command (#573). main validates
// the flag values; runServer wires the surface from them.
type inviteCfg struct {
	sponsorPct   float64
	cosignerPct  float64
	sponsorWait  time.Duration
	cosignerWait time.Duration
	maxMembers   int
	founder      string
	smtpAddr     string
	smtpFrom     string
	onRedeemCmd  string
}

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
	if err := validateOnRedeemCmd(c.onRedeemCmd); err != nil {
		return err
	}
	return nil
}

func (c *inviteCfg) limits() invite.Limits {
	return invite.Limits{
		SponsorPct:      c.sponsorPct,
		CosignerPct:     c.cosignerPct,
		SponsorMaxWait:  c.sponsorWait,
		CosignerMaxWait: c.cosignerWait,
		MaxMembers:      c.maxMembers,
	}
}

func senderOf(c *inviteCfg) mail.Sender {
	if c.smtpAddr == "" || c.smtpFrom == "" {
		return nil
	}
	return &mail.SMTP{Addr: c.smtpAddr, From: c.smtpFrom}
}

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
	fs.StringVar(
		&c.onRedeemCmd, "on-redeem-cmd", "",
		"command the hall execs after a successful invite redemption "+
			"(#573): one program path, no shell, run once per redeem off "+
			"the reply — the hall passes --member NAME --email EMAIL "+
			"--code CODE as separate argv entries, and the outcome lands "+
			"in the log; a failing hook never fails the redeem. Empty: "+
			"no hook",
	)
	return c
}

func (s *inviteSurface) memberFacts(
	ctx context.Context,
	w http.ResponseWriter,
	name string,
) (invite.Member, bool) {
	if err := s.led.EnsureMember(ctx, name); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return invite.Member{}, false
	}
	facts, err := s.factsOf(ctx, name)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return invite.Member{}, false
	}
	return facts, true
}

func (s *inviteSurface) ruleFrame(
	ctx context.Context, w http.ResponseWriter,
) (invite.Guild, bool) {
	frame, err := s.frame(ctx)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return invite.Guild{}, false
	}
	return frame, true
}

func inviteWiringOf(
	cfg serverCfg,
	memberTokens membertoken.Store,
	led *ledger.Store,
	base string,
	rel *release.Channel,
	log *slog.Logger,
	senders *mailSenders,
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
		floorDefault: cfg.floor, senders: senders, releases: rel != nil,
		cosign: cosignMailOf(
			cfg.notify, cfg.inv.smtpAddr, cfg.guildName, log, senders,
		),
		onRedeem: onRedeemHookOf(cfg.inv.onRedeemCmd, log, senders),
	}
}

func inviteLookupOf(
	led *ledger.Store,
	log *slog.Logger,
) func(context.Context, string) (foyer.InviteView, error) {
	if led == nil {
		return nil
	}
	return func(ctx context.Context, code string) (foyer.InviteView, error) {
		inv, err := led.InvitationByCode(ctx, code)
		if err != nil {
			// A store fault is not an unknown code: the ledger may
			// hold a live attestation it could not read, and the
			// pages must not call it spent. The truth goes to the
			// log; the pages get the unreadable refusal — the same
			// fail-loud line the mint doors hold for a broken store.
			log.Error(
				"invite lookup failed on the hall's side — the pages got "+
					"the fixed refusal",
				"code", code, "err", err,
			)
			return foyer.InviteView{},
				fmt.Errorf("invite lookup: %w", foyer.ErrInviteUnreadable)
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

	// releases is the release channel's presence (#482): the
	// invite mail's recipe pointer rides it. A hall with no
	// channel serves no /guild-recipe — mountReleaseChannel
	// mounts nothing — so its mail carries no pointer.
	releases bool
	// floorDefault is the assembly's floor for members without a
	// floors row — the number standing is judged against.
	floorDefault int64
	// senders tracks the invite's send goroutines, so the
	// shutdown cancels and joins them instead of abandoning them
	// mid-retry (#453).
	senders *mailSenders
	// cosign is the pending-cosign doorbell (#517): the mail a
	// fresh draft sends its eligible cosigners. nil (no inbox
	// configured) mails nothing — the draft stands either way,
	// and guild invite pending stays the fallback.
	cosign *cosignMail
	// onRedeem is the on-redeem hook (#573): the deployment's
	// command the hall execs after a grant commits. nil (the
	// flag unset) mounts nothing — the redeem carries on with
	// no external command.
	onRedeem *onRedeemHook
}

func (s *inviteSurface) frame(ctx context.Context) (invite.Guild, error) {
	g, err := s.led.Genesis(ctx)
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

func (s *inviteSurface) factsOf(
	ctx context.Context, name string,
) (invite.Member, error) {
	m := invite.Member{Name: name, GoodStanding: true}
	joined, elevated, ok, err := s.led.MemberFacts(ctx, name)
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
	bal, err := s.led.Balance(ctx, name)
	if err != nil {
		return m, err
	}
	floor := s.floorDefault
	if f, ok, err := s.led.Floor(ctx, name); err != nil {
		return m, err
	} else if ok {
		floor = f
	}
	m.GoodStanding = bal >= floor
	return m, nil
}

func mountInvitationRoutes(mux *http.ServeMux, s *inviteSurface) {
	mux.Handle("POST /invitations", s.auth(s.draftHandler))
	mux.Handle("POST /invitations/{id}/cosign", s.auth(s.cosignHandler))
	mux.Handle("GET /invitations", s.auth(s.listHandler))
	mux.Handle("GET /invitations/pending", s.auth(s.pendingHandler))
	mux.Handle("GET /invitations/{id}", s.auth(s.getHandler))
}

// bearerAuth is the member-token gate shared by the invite and
// member surfaces. A valid Bearer token resolves to a member, and
// the wrapped handler runs with that member.
func bearerAuth(
	tokens membertoken.Store,
	unauthorized func(http.ResponseWriter),
	next func(http.ResponseWriter, *http.Request, string),
) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		tok, ok := membertoken.Bearer(req)
		if !ok {
			unauthorized(w)
			return
		}
		member, ok := tokens.Lookup(req.Context(), tok)
		if !ok {
			unauthorized(w)
			return
		}
		next(w, req, member)
	})
}

func (s *inviteSurface) auth(
	next func(http.ResponseWriter, *http.Request, string),
) http.Handler {
	return bearerAuth(s.memberTokens, s.unauthorized, next)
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
	if !decodeBody(w, req, &body, "the draft is one JSON object: invitee, email, "+
		"reason") {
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
	if err := s.led.EnsureMember(req.Context(), member); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	frame, err := s.frame(req.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if !s.draftGate(req.Context(), w, frame, member) {
		return
	}
	if invite.SelfExecutes(s.founder, member) {
		code, err := invite.NewCode()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		inv, err := s.led.SelfExecuteInvitation(
			req.Context(),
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
		req.Context(),
		body.Invitee, body.Email, body.Reason, member,
	)
	if err != nil {
		serveDraftError(w, err)
		return
	}
	// The cosign doorbell (#517): the reply does not wait on the
	// mail, and the mail never fails the draft.
	s.notifyCosigners(inv, frame)
	s.serveAttestation(w, http.StatusCreated, inv)
}

func serveDraftError(w http.ResponseWriter, err error) {
	if errors.Is(err, ledger.ErrSystemMember) {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	http.Error(w, err.Error(), http.StatusInternalServerError)
}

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
	signed, ok := s.authorizeCosigner(req.Context(), w, member, id)
	if !ok {
		return
	}
	minted, ok := s.mintSigned(req.Context(), w, signed)
	if !ok {
		return
	}
	s.deliver(minted)
	s.serveAttestation(w, http.StatusOK, minted)
}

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

func (s *inviteSurface) authorizeCosigner(
	ctx context.Context,
	w http.ResponseWriter,
	member string,
	id int64,
) (*ledger.Invitation, bool) {
	inv, err := s.led.Invitation(ctx, id)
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
	facts, ok := s.memberFacts(ctx, w, member)
	if !ok {
		return nil, false
	}
	frame, ok := s.ruleFrame(ctx, w)
	if !ok {
		return nil, false
	}
	if err := invite.MayCosign(frame, facts); err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return nil, false
	}
	signed, err := s.led.CosignInvitation(ctx, id, member)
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

func (s *inviteSurface) mintSigned(
	ctx context.Context,
	w http.ResponseWriter,
	signed *ledger.Invitation,
) (*ledger.Invitation, bool) {
	code, err := invite.NewCode()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return nil, false
	}
	minted, err := s.led.MintInvitation(
		ctx, signed.ID, code, time.Now().Add(invite.CodeTTL),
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
// The send rides its own goroutine (#323): a greylist window runs
// minutes, and the retry budget must not block the sponsor's draft
// or cosign reply. The log line moves with the send — the failure
// logs after the retries are exhausted, not at the first refusal,
// and the minted code stays retrievable throughout. The shutdown
// cancels the senders' context and joins the send with a cap
// (#453): a send parked in its backoff wakes on the cancel, and
// the code waits for hand-delivery exactly as a failed send would.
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
		s.signupURL(inv.Code), s.recipeURL(),
		expiresOf(inv),
	)
	// The send rides its own goroutine and outlives the request;
	// the senders' context bounds it, so the shutdown's cancel
	// wakes the backoff instead of the process exiting under it
	// (#453).
	s.senders.start("invite mail", func(ctx context.Context) {
		if err := mail.SendWithRetry(
			ctx, s.sender, inv.Email, subject, body, mail.RetryCfg{},
		); err != nil {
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
	})
}

func (s *inviteSurface) signupURL(code string) string {
	return strings.TrimRight(s.base, "/") + "/signup/" + code
}

// recipeURL is the pointer the invite mail carries to the hall's
// agent recipe (#482). A hall with no release channel serves no
// recipe, so its mail omits the pointer — the joined page hides
// the URL in the same case.
func (s *inviteSurface) recipeURL() string {
	if !s.releases {
		return ""
	}
	return strings.TrimRight(s.base, "/") + "/guild-recipe"
}

func (s *inviteSurface) badgesOf(
	ctx context.Context, member string,
) account.Invites {
	frame, err := s.frame(ctx)
	if err != nil {
		return refuseAll("the ledger has no genesis (" + err.Error() + ")")
	}
	facts, err := s.factsOf(ctx, member)
	if err != nil {
		return refuseAll(err.Error())
	}
	var b account.Invites
	// The cap rides the invite badge (#280): a full guild offers
	// no draft to anyone, the founder included, and the badge
	// says the same word the API would. The cosign badge is
	// untouched — cosigning an existing draft may proceed, and the
	// redemption backstop catches overflow.
	members, err := s.led.MemberCount(ctx)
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

func refuseAll(why string) account.Invites {
	return account.Invites{NotInvite: why, NotCosign: why}
}

func signupOf(
	s *inviteSurface,
) func(context.Context, string, string) (foyer.SignupGrant, error) {
	if s == nil {
		return nil
	}
	return func(
		ctx context.Context, code, name string,
	) (foyer.SignupGrant, error) {
		if !invite.ValidCode(code) {
			return foyer.SignupGrant{}, foyer.ErrInviteUnknown
		}
		inv, err := s.led.InvitationByCode(ctx, code)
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
		if err := admitGate(ctx, s.led, s.limits.MaxMembers, name); err != nil {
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
		if err := s.led.GrantRedeemed(
			ctx, inv.ID, name, hashHex, s.limits.MaxMembers,
		); err != nil {
			return foyer.SignupGrant{}, s.grantRefusal(err, code)
		}
		// The grant is committed; the hook runs off the reply
		// (#573). A nil hook is the flag's absence, not a fault.
		s.onRedeem.redeem(inv)
		return foyer.SignupGrant{Member: name, Token: tok}, nil
	}
}

// grantRefusal classifies the grant's own refusals, both of which
// rolled back whole — no member row, no token behind. The
// once-gate's loss (ErrInvitationSpent) is another hand's win on the
// same code; the cap's backstop (ErrGuildFull) lost a race the
// admit gate could not see, and the code stays live for when a slot
// opens. Every other failure speaks through the hall's fixed
// refusal.
func (s *inviteSurface) grantRefusal(err error, code string) error {
	if errors.Is(err, ledger.ErrInvitationSpent) {
		return foyer.ErrInviteSpent
	}
	if errors.Is(err, ledger.ErrGuildFull) {
		return foyer.ErrGuildFull
	}
	return s.broken(err, "grant", code)
}

func (s *inviteSurface) broken(err error, what, subject string) error {
	s.log.Error(
		"signup failed on the hall's side — the client got the fixed refusal",
		"what", what, "subject", subject, "err", err,
	)
	return fmt.Errorf("signup: %w", foyer.ErrInviteBroken)
}
