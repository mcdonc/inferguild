// The absence doorbell (#122): the hall's sweep on a timer, three
// states, three postures. Probe pause (state 1) never notifies — a
// pause keeps the advertisement's model list and only flips the
// state field, so presence is connection plus advertisement, and a
// paused node refreshes its clock like any other working one. A
// node gone quiet (state 2) mails its owner once per quiet spell at
// the hold: disconnected, or a cataloged slot that vanished while
// the node stayed up. A catalog promise with no serving node
// (state 3) mails the founder once per quiet spell at its own hold.
// Mail is the doorbell: advisory, best-effort, one warning per
// failed send — the absence tables in the ledger and the live
// registry are the truth. The owner gets at most one mail per UTC
// day whatever fires; the founder's mail keeps the per-episode
// rule.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/mcdonc/inferguild/internal/catalog"
	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/identity"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/mail"
	"github.com/spf13/pflag"
)

// Defaults: the owner hears at a week, the founder at three days,
// and the hall checks every quarter hour. Absence is days — the
// sweep has no reason to outrun its own holds — and every timing is
// injectable, so the tests and the lane run in seconds.
const (
	defaultAbsenceOwnerAfter = 7 * 24 * time.Hour
	defaultAbsenceModelAfter = 3 * 24 * time.Hour
	defaultAbsenceSweep      = 15 * time.Minute
)

// absenceCfg is the doorbell's flags (#122). The holds are
// durations (the duration-flag precedent): the deployed shape is
// days, the lane's is seconds, and 0s disables the respective mail.
type absenceCfg struct {
	ownerAfter time.Duration // the quiet hold behind the owner mail
	modelAfter time.Duration // the zero-serving hold behind the founder mail
	sweep      time.Duration // the tick
}

func addAbsenceFlags(fs *pflag.FlagSet) *absenceCfg {
	c := &absenceCfg{}
	fs.DurationVar(&c.ownerAfter, "absence-owner-after",
		defaultAbsenceOwnerAfter,
		"the quiet hold that fires the owner's doorbell (#122): a node "+
			"disconnected, or a cataloged slot vanished while the node stayed "+
			"up, for this long mails the member once (default 168h — 7 days; "+
			"0s disables owner mail)",
	)
	fs.DurationVar(&c.modelAfter, "absence-model-after",
		defaultAbsenceModelAfter,
		"the zero-serving hold that fires the founder's doorbell (#122): "+
			"a cataloged model no connected node advertises for this long "+
			"mails the founder once (default 72h — 3 days; 0s disables it)",
	)
	fs.DurationVar(&c.sweep, "absence-sweep", defaultAbsenceSweep,
		"how often the hall checks for absence (#122; default 15m)",
	)
	return c
}

func (c *absenceCfg) validate() error {
	if c.ownerAfter < 0 || c.modelAfter < 0 {
		return errors.New(
			"--absence-owner-after and --absence-model-after cannot be " +
				"negative — 0s disables the respective mail",
		)
	}
	return nil
}

// absenceSweeper is the doorbell's wired shape: the registry read,
// the cataloged id set, the node→member bindings, the ledger that
// holds the absence tables, and the mail transport the notify flags
// resolve. Built once at boot; nil (no inbox configured) sweeps
// nothing — a doorbell with no relay is not a doorbell. ctx is the
// shutdown handle startAbsenceSweep installs; nil (the tests drive
// sweep directly) never stops a sweep.
type absenceSweeper struct {
	nodes     func() []hub.Node
	cataloged func() []string
	memberOf  func(context.Context, string) (member string, ok bool, err error)
	led       *ledger.Store
	sender    mail.Sender
	founder   string
	guild     string
	cfg       absenceCfg
	now       func() time.Time
	log       *slog.Logger
	ctx       context.Context
}

func (s *absenceSweeper) stopped() bool {
	return s.ctx != nil && s.ctx.Err() != nil
}

// absenceCtx resolves the context the absence sweep's queries ride:
// the shutdown handle startAbsenceSweep installs, so a shutdown
// cuts a sweep mid-query. A sweeper built without that handle (the
// tests drive the sweep directly) rides a context of its own.
func (s *absenceSweeper) absenceCtx() context.Context {
	if s.ctx != nil {
		return s.ctx
	}
	return context.Background()
}

func absenceSweeperOf(
	cfg absenceCfg,
	notify notifyCfg,
	smtpAddr, guild string,
	h *hub.Hub,
	store identity.Store,
	led *ledger.Store,
	cat *catalog.Service,
	log *slog.Logger,
) *absenceSweeper {
	sender := notify.senderOf(smtpAddr)
	if sender == nil {
		return nil
	}
	return &absenceSweeper{
		nodes:     h.Nodes,
		cataloged: catalogIDsOf(cat),
		memberOf:  memberBindingOf(store),
		led:       led,
		sender:    sender,
		founder:   notify.email,
		guild:     guild,
		cfg:       cfg,
		now:       time.Now,
		log:       log,
	}
}

func catalogIDsOf(cat *catalog.Service) func() []string {
	return func() []string {
		entries := cat.Entries()
		ids := make([]string, 0, len(entries))
		for i := range entries {
			ids = append(ids, entries[i].ID)
		}
		return ids
	}
}

func memberBindingOf(
	store identity.Store,
) func(context.Context, string) (string, bool, error) {
	return func(ctx context.Context, nodeID string) (string, bool, error) {
		_, member, ok, err := store.Lookup(ctx, nodeID)
		return member, ok, err
	}
}

func startAbsenceSweep(
	s *absenceSweeper,
) (context.CancelFunc, <-chan struct{}) {
	if s == nil {
		return func() {}, nil
	}
	every := s.cfg.sweep
	if every <= 0 {
		every = defaultAbsenceSweep
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	s.ctx = ctx
	go func() {
		defer close(done)
		ticker := time.NewTicker(every)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.sweep()
			}
		}
	}()
	return cancel, done
}

// absenceTick is one sweep's snapshot: the clock, the cataloged id
// set, the live registry, and the persisted observations as they
// stood after this tick's refresh.
type absenceTick struct {
	now   time.Time
	today string
	cat   map[string]bool
	nodes map[string]hub.Node
	rows  map[string]map[string]time.Time // node → model → last seen
}

// untracked answers whether a node still names a member. A store
// fault is not that answer: the sweeper cannot decide, and the
// destructive legs must skip the node — a fault misread as
// "nobody's node" would delete episodes and seen rows for a
// node that may still be bound (#412).
func (s *absenceSweeper) untracked(nodeID string) (bool, error) {
	member, ok, err := s.memberOf(s.absenceCtx(), nodeID)
	if err != nil {
		return false, err
	}
	return !ok || member == "", nil
}

func (s *absenceSweeper) sweep() {
	if s.stopped() {
		return
	}
	t := s.snapshot()
	s.forgetUntracked(t)
	if s.stopped() {
		return
	}
	s.observe(t)
	if s.stopped() {
		return
	}
	if err := s.reload(t); err != nil {
		s.log.Warn(
			"absence sweep skipped — the next tick retries",
			"err", err,
		)
		return
	}
	s.sweepOwner(t)
	if s.stopped() {
		return
	}
	s.sweepFounder(t)
}

func (s *absenceSweeper) snapshot() *absenceTick {
	t := &absenceTick{now: s.now()}
	t.today = t.now.UTC().Format("2006-01-02")
	t.cat = make(map[string]bool)
	for _, id := range s.cataloged() {
		t.cat[id] = true
	}
	t.nodes = make(map[string]hub.Node)
	for _, n := range s.nodes() {
		t.nodes[n.ID] = n
	}
	return t
}

func (s *absenceSweeper) forgetUntracked(t *absenceTick) {
	eps, err := s.led.AbsenceEpisodes(s.absenceCtx())
	if err != nil {
		s.log.Warn("absence episode list failed", "err", err)
		return
	}
	s.forgetEpisodes(eps, t)
	rows, err := s.led.AbsenceSeen(s.absenceCtx())
	if err != nil {
		s.log.Warn("absence seen list failed", "err", err)
		return
	}
	s.forgetSeenRows(rows, t)
}

// forgetEpisodes drops the episodes whose subject left: a model
// the catalog no longer lists, or a node the store no longer
// tracks. A node whose binding lookup faults is skipped — a fault
// is not "nobody's node" (#412).
func (s *absenceSweeper) forgetEpisodes(
	eps []ledger.AbsenceEpisode, t *absenceTick,
) {
	for _, ep := range eps {
		switch ep.Kind {
		case ledger.AbsenceModel:
			if !t.cat[ep.Subject] {
				s.drop("episode", ep.Subject, ledger.AbsenceModel)
			}
		case ledger.AbsenceNode:
			un, uerr := s.untracked(ep.Subject)
			if uerr != nil {
				s.log.Warn(
					"absence forget skipped — the binding lookup failed",
					"node", ep.Subject, "err", uerr,
				)
				continue
			}
			if un {
				s.drop("episode", ep.Subject, ledger.AbsenceNode)
			}
		}
	}
}

// forgetSeenRows drops the seen rows whose subject left. A revoked
// node's session row reads by nothing — the owner pass skips the
// node and the founder clock skips the empty model — so it goes
// when the node does. The model rows stay: they are the founder's
// clock. A node whose binding lookup faults is skipped, not
// forgotten (#412).
func (s *absenceSweeper) forgetSeenRows(
	rows []ledger.AbsenceSeen, t *absenceTick,
) {
	for _, r := range rows {
		if r.Model == "" {
			un, uerr := s.untracked(r.Node)
			if uerr != nil {
				s.log.Warn(
					"absence forget skipped — the binding lookup failed",
					"node", r.Node, "err", uerr,
				)
				continue
			}
			if un {
				if err := s.led.DropAbsenceSeen(s.absenceCtx(), r.Node, ""); err != nil {
					s.log.Warn("absence forget failed", "what", "seen node",
						"a", r.Node, "b", "", "err", err)
				}
			}
			continue
		}
		if !t.cat[r.Model] {
			s.drop("seen model", r.Node, r.Model)
		}
	}
}

func (s *absenceSweeper) drop(what, a, b string) {
	var err error
	switch {
	case b == "":
		err = s.led.DropAbsenceNode(s.absenceCtx(), a)
	case what == "seen model":
		err = s.led.DropAbsenceSeen(s.absenceCtx(), a, b)
	default:
		err = s.led.DropAbsenceEpisode(s.absenceCtx(), a, b)
	}
	if err != nil {
		s.log.Warn("absence forget failed", "what", what, "a", a, "b", b,
			"err", err)
	}
}

func (s *absenceSweeper) observe(t *absenceTick) {
	for id, n := range t.nodes {
		un, err := s.untracked(id)
		if err != nil {
			// A fault is not "nobody's node": skip the observation,
			// and the next tick retries with the store's answer.
			s.log.Warn("absence observe skipped — the binding lookup failed",
				"node", id, "err", err)
			continue
		}
		if un || !n.Connected {
			continue
		}
		s.setSeen(id, "", t.now)
		if n.Capacity == nil {
			continue
		}
		for i := range n.Capacity.Models {
			m := n.Capacity.Models[i].ID
			if t.cat[m] {
				s.setSeen(id, m, t.now)
			}
		}
	}
}

func (s *absenceSweeper) setSeen(node, model string, at time.Time) {
	if err := s.led.SetAbsenceSeen(s.absenceCtx(), node, model, at); err != nil {
		s.log.Warn("absence observe failed", "node", node, "model", model,
			"err", err)
	}
}

func (s *absenceSweeper) reload(t *absenceTick) error {
	rows, err := s.led.AbsenceSeen(s.absenceCtx())
	if err != nil {
		return err
	}
	t.rows = make(map[string]map[string]time.Time)
	for _, r := range rows {
		if t.rows[r.Node] == nil {
			t.rows[r.Node] = make(map[string]time.Time)
		}
		t.rows[r.Node][r.Model] = r.LastSeen
	}
	return nil
}

// quiet is one node's absence condition set: the mail lines and the
// earliest last-seen they count from — the episode's open date.
type quiet struct {
	lines []string
	since time.Time
}

// modelLast is one model's last serving node and when it last
// advertised — the founder pass's absence clock.
type modelLast struct {
	node string
	at   time.Time
}

func (s *absenceSweeper) sweepOwner(t *absenceTick) {
	perNode, undecided := s.ownerQuiet(t)
	nodeEps, pending := s.ownerEpisodes(perNode, undecided)
	s.mailOwners(t, nodeEps, pending)
}

// ownerQuiet walks the seen rows into the quiet map, and names the
// nodes it cannot decide: a node whose binding lookup faulted is
// neither mailed (no member to address) nor resolved (the spell
// cannot be judged) — its episode stands until the store answers
// again (#412).
func (s *absenceSweeper) ownerQuiet(
	t *absenceTick,
) (map[string]*quiet, map[string]bool) {
	perNode := map[string]*quiet{}
	undecided := map[string]bool{}
	for node, models := range t.rows {
		un, err := s.untracked(node)
		if err != nil {
			s.log.Warn("absence owner pass skipped a node — the binding "+
				"lookup failed", "node", node, "err", err)
			undecided[node] = true
			continue
		}
		if un {
			continue
		}
		n, live := t.nodes[node]
		connected := live && n.Connected
		if connected {
			for m, last := range models {
				if m == "" || !s.expired(t, last, s.cfg.ownerAfter) {
					continue
				}
				s.addQuiet(perNode, node,
					absenceModelLine(node, m, last), last)
			}
			continue
		}
		last, has := models[""]
		if !has || !s.expired(t, last, s.cfg.ownerAfter) {
			continue
		}
		s.addQuiet(perNode, node, absenceOfflineLine(node, last), last)
	}
	return perNode, undecided
}

func (s *absenceSweeper) ownerEpisodes(
	perNode map[string]*quiet,
	undecided map[string]bool,
) (map[string]ledger.AbsenceEpisode, map[string][]string) {
	eps, err := s.led.AbsenceEpisodes(s.absenceCtx())
	if err != nil {
		s.log.Warn("absence owner pass skipped", "err", err)
		return nil, nil
	}
	nodeEps := make(map[string]ledger.AbsenceEpisode)
	for _, ep := range eps {
		if ep.Kind == ledger.AbsenceNode {
			nodeEps[ep.Subject] = ep
		}
	}
	pending := make(map[string][]string) // member → nodes to mail
	for node, q := range perNode {
		member, _, merr := s.memberOf(s.absenceCtx(), node)
		if merr != nil {
			// The quiet verdict stood on this tick's earlier read; a
			// fault between the two leaves the mail keyed to no member,
			// and the send defers. Loud, so the operator sees the
			// flaky store (#412).
			s.log.Warn("absence owner mail keyed to no member — the "+
				"binding lookup failed", "node", node, "err", merr)
		}
		ep, open := nodeEps[node]
		if open && ep.Mailed() {
			continue
		}
		if !open {
			ep = ledger.AbsenceEpisode{
				Subject:  node,
				Kind:     ledger.AbsenceNode,
				OpenedAt: q.since,
			}
			if err := s.led.SetAbsenceEpisode(s.absenceCtx(), ep); err != nil {
				s.log.Warn("absence episode open failed", "node", node,
					"err", err)
				continue
			}
			nodeEps[node] = ep
			if _, has, _ := s.led.AddressOf(s.absenceCtx(), member); !has {
				s.log.Info(
					"absence owner mail skipped: no address on file — "+
						"the episode stays open",
					"member", member, "node", node,
				)
			}
		}
		pending[member] = append(pending[member], node)
	}
	for _, ep := range nodeEps {
		if undecided[ep.Subject] {
			// The store would not answer for this node: the episode
			// stands, and the next tick judges it (#412).
			continue
		}
		if _, still := perNode[ep.Subject]; !still {
			s.drop("episode", ep.Subject, ledger.AbsenceNode)
		}
	}
	return nodeEps, pending
}

func (s *absenceSweeper) expired(
	t *absenceTick, last time.Time, hold time.Duration,
) bool {
	return hold > 0 && t.now.Sub(last) >= hold
}

func (s *absenceSweeper) addQuiet(
	perNode map[string]*quiet, node, line string, last time.Time,
) {
	q := perNode[node]
	if q == nil {
		q = &quiet{since: last}
		perNode[node] = q
	}
	q.lines = append(q.lines, line)
	if last.Before(q.since) {
		q.since = last
	}
}

func (s *absenceSweeper) mailOwners(
	t *absenceTick,
	nodeEps map[string]ledger.AbsenceEpisode,
	pending map[string][]string,
) {
	for member, nodes := range pending {
		to, ok, err := s.led.AddressOf(s.absenceCtx(), member)
		if err != nil {
			s.log.Warn("absence owner mail skipped: the address lookup "+
				"failed", "member", member, "err", err)
			continue
		}
		if !ok {
			continue // logged once, when the episode opened
		}
		day, capped, err := s.led.AbsenceOwnerMailDay(s.absenceCtx(), member)
		if err != nil {
			s.log.Warn("absence owner mail skipped: the cap lookup "+
				"failed", "member", member, "err", err)
			continue
		}
		if capped && day == t.today {
			continue // the daily cap: tomorrow's sweep carries it
		}
		var lines []string
		for _, node := range nodes {
			lines = append(lines, s.perNodeLines(t, node)...)
		}
		if len(lines) == 0 {
			continue
		}
		subject, body := ownerAbsenceMail(s.guild, lines)
		if err := s.sender.Send(to, subject, body); err != nil {
			s.log.Warn(
				"absence owner mail failed — the episodes stay open and "+
					"the next tick retries",
				"to", to, "member", member, "err", err,
			)
			continue
		}
		s.log.Info("absence owner mail mailed",
			"to", to, "member", member, "nodes", strings.Join(nodes, ","))
		if err := s.led.SetAbsenceOwnerMailDay(
			s.absenceCtx(), member, t.today,
		); err != nil {
			s.log.Warn("absence owner cap write failed", "member", member,
				"err", err)
		}
		// The cap write and the episode writes are two statements,
		// not one transaction: a crash between them spends the day
		// on a mail whose episodes stay unmailed, or re-mails one
		// spell once after a restart. Both windows are bounded by
		// the anti-nag contract around them — the cap and the
		// per-episode mailed flag — and no window loses a verdict.
		for _, node := range nodes {
			ep := nodeEps[node]
			ep.MailedAt = t.now
			if err := s.led.SetAbsenceEpisode(s.absenceCtx(), ep); err != nil {
				s.log.Warn("absence episode mail write failed",
					"node", node, "err", err)
			}
		}
	}
}

func (s *absenceSweeper) perNodeLines(
	t *absenceTick, node string,
) []string {
	models := t.rows[node]
	if models == nil {
		return nil
	}
	n, live := t.nodes[node]
	connected := live && n.Connected
	var lines []string
	if connected {
		for m, last := range models {
			if m == "" || !s.expired(t, last, s.cfg.ownerAfter) {
				continue
			}
			lines = append(lines, absenceModelLine(node, m, last))
		}
		return lines
	}
	if last, has := models[""]; has {
		lines = append(lines, absenceOfflineLine(node, last))
	}
	return lines
}

func (s *absenceSweeper) sweepFounder(t *absenceTick) {
	served, lastBy := s.founderFacts(t)
	eps, err := s.led.AbsenceEpisodes(s.absenceCtx())
	if err != nil {
		s.log.Warn("absence founder pass skipped", "err", err)
		return
	}
	modelEps := make(map[string]ledger.AbsenceEpisode)
	for _, ep := range eps {
		if ep.Kind == ledger.AbsenceModel {
			modelEps[ep.Subject] = ep
		}
	}
	for m := range t.cat {
		if served[m] {
			// A served model's open episode closes whatever the flag
			// says: the hold gates new rings, never the resolution of
			// an old one.
			if _, open := modelEps[m]; open {
				s.drop("episode", m, ledger.AbsenceModel)
			}
			continue
		}
		s.founderRing(t, m, lastBy, modelEps)
	}
}

func (s *absenceSweeper) founderFacts(
	t *absenceTick,
) (map[string]bool, map[string]modelLast) {
	served := make(map[string]bool)
	for _, n := range t.nodes {
		if !n.Connected || n.Capacity == nil {
			continue
		}
		for i := range n.Capacity.Models {
			if t.cat[n.Capacity.Models[i].ID] {
				served[n.Capacity.Models[i].ID] = true
			}
		}
	}
	lastBy := make(map[string]modelLast)
	for node, models := range t.rows {
		for m, last := range models {
			if m == "" {
				continue
			}
			if cur, has := lastBy[m]; !has || last.After(cur.at) {
				lastBy[m] = modelLast{node: node, at: last}
			}
		}
	}
	return served, lastBy
}

func (s *absenceSweeper) founderRing(
	t *absenceTick,
	m string,
	lastBy map[string]modelLast,
	modelEps map[string]ledger.AbsenceEpisode,
) {
	if s.cfg.modelAfter <= 0 {
		return // the founder hears nothing
	}
	info, has := lastBy[m]
	if !has || !s.expired(t, info.at, s.cfg.modelAfter) {
		return // never served, or the hold has not run out
	}
	ep, open := modelEps[m]
	if open && ep.Mailed() {
		return // the spell had its mail
	}
	if !open {
		ep = ledger.AbsenceEpisode{
			Subject:  m,
			Kind:     ledger.AbsenceModel,
			Detail:   info.node,
			OpenedAt: info.at,
		}
		if err := s.led.SetAbsenceEpisode(s.absenceCtx(), ep); err != nil {
			s.log.Warn("absence episode open failed", "model", m,
				"err", err)
			return
		}
	}
	member, _, _ := s.memberOf(s.absenceCtx(), ep.Detail)
	subject, body := founderAbsenceMail(
		s.guild, m, ep.OpenedAt, ep.Detail, member,
	)
	if err := s.sender.Send(s.founder, subject, body); err != nil {
		s.log.Warn(
			"absence founder mail failed — the episode stays open "+
				"and the next tick retries",
			"to", s.founder, "model", m, "err", err,
		)
		return
	}
	s.log.Info("absence founder mail mailed",
		"to", s.founder, "model", m)
	ep.MailedAt = t.now
	if err := s.led.SetAbsenceEpisode(s.absenceCtx(), ep); err != nil {
		s.log.Warn("absence episode mail write failed", "model", m,
			"err", err)
	}
}

func absenceNote(c absenceCfg, notify notifyCfg) string {
	if notify.email == "" {
		return ""
	}
	return "absence doorbell: owner mail after " +
		c.ownerAfter.String() + ", founder model mail after " +
		c.modelAfter.String()
}

func absenceOfflineLine(node string, last time.Time) string {
	return fmt.Sprintf("%s — hasn't offered capacity since %s",
		node, last.Format("Mon, Jan 2"))
}

func absenceModelLine(node, model string, last time.Time) string {
	return fmt.Sprintf("%s — model %s no longer advertised since %s",
		node, model, last.Format("Mon, Jan 2"))
}

func ownerAbsenceMail(guild string, lines []string) (string, string) {
	subject := guild + ": your beadle has gone quiet"
	var b strings.Builder
	if len(lines) == 1 {
		b.WriteString("A machine of yours has gone quiet on the club.\n\n")
	} else {
		b.WriteString("Machines of yours have gone quiet on the club.\n\n")
	}
	for _, line := range lines {
		fmt.Fprintf(&b, "  %s\n", line)
	}
	b.WriteString(`
If a box retired or an engine moved, ignore this. If not, guild
status shows what the hall sees, and the install one-liner is on
the front door.

You get one mail per absence, and at most one per day.
No reminders between mails.
`)
	return subject, b.String()
}

func founderAbsenceMail(
	guild, model string, since time.Time, node, member string,
) (string, string) {
	subject := guild + ": catalog model unanswerable - " + model
	var b strings.Builder
	fmt.Fprintf(&b, "%s has been unanswerable since %s — ",
		model, since.Format("Mon, Jan 2"))
	if member != "" {
		fmt.Fprintf(&b, "the last serving node was %s's %s.\n\n",
			member, node)
	} else {
		fmt.Fprintf(&b, "the last serving node was %s.\n\n", node)
	}
	b.WriteString(`The catalog promises the model; no connected node
advertises it now. Delist it by a hand edit, or wait for the
node's return. This is the only mail about this absence. You
will not hear from us again unless the model goes quiet again
after being served.
`)
	return subject, b.String()
}
