// Package invite is the invitation's rulebook (#117): the tenure
// math, the two-signature policy decisions, the guild's member cap
// (#280), the code mint, and the invite mail's text — all pure, no
// store and no HTTP, so the properties the issue pins (never wait
// longer than the cap; the percentage only shortens the wait; no
// code before both signatures; no invitation past the member cap)
// are testable without a ledger.
//
// The store half lives in internal/ledger (the attestation rows and
// their guarded lifecycle); the guildhall wires the two together
// and mounts the surfaces. This package owns the words the rules
// speak in refusals, so a member refused at the API hears the same
// sentence the tab's badge computes from (#158: the badges left the
// page for the tab).
package invite

import (
	"fmt"
	"math"
	"strings"
	"time"
)

// Limits is the resolved flag set: the two tenure percentages of
// guild lifetime and the two high-water caps that bound them (0
// disables a cap, leaving the pure-percentage rule), and the
// guild's member cap (#280) — the most enabled members the hall
// holds before it stops offering invitations (0 disables).
type Limits struct {
	SponsorPct      float64 // percent of guild lifetime a sponsor needs
	CosignerPct     float64 // percent of guild lifetime a cosigner needs
	SponsorMaxWait  time.Duration
	CosignerMaxWait time.Duration
	MaxMembers      int // enabled members the guild holds; 0 = no cap
}

// Validate refuses the limits no guild can mean: a percentage
// outside (0, 100] never qualifies anyone (0 means everyone, 100 or
// more means nobody without a cap), a negative cap is a
// duration typo, and a negative member cap is the same typo one
// knob over. NaN is refused with them: it passes no comparison at
// all, so it slips past the range check and turns the tenure
// threshold into garbage that admits everyone.
func (l Limits) Validate() error {
	for _, p := range []struct {
		flag string
		pct  float64
	}{
		{"--invite-since", l.SponsorPct},
		{"--cosign-since", l.CosignerPct},
	} {
		if math.IsNaN(p.pct) || p.pct <= 0 || p.pct > 100 {
			return fmt.Errorf(
				"%s is %g — a percentage of guild lifetime, in (0, 100]",
				p.flag, p.pct,
			)
		}
	}
	for _, c := range []struct {
		flag string
		cap  time.Duration
	}{
		{"--invite-max-wait", l.SponsorMaxWait},
		{"--cosign-max-wait", l.CosignerMaxWait},
	} {
		if c.cap < 0 {
			return fmt.Errorf(
				"%s is %s — a high-water cap is zero (disabled) or positive",
				c.flag, c.cap,
			)
		}
	}
	if l.MaxMembers < 0 {
		return fmt.Errorf(
			"--max-members is %d — the cap is zero (no cap) or a positive "+
				"member count",
			l.MaxMembers,
		)
	}
	return nil
}

// never is the wait no tenure reaches: the answer a percentage
// that qualifies nobody produces. The percentage leg at pct ≥ 100
// has no solution, and a non-finite pct converts to the
// indefinite integer — a number every comparison reads backwards.
const never = time.Duration(1) << 62

// nonFinite reports whether pct is a value no rule can read: NaN
// passes no comparison, and both infinities convert to the
// indefinite integer. Validate refuses all three at the flags;
// the guards below hold the same line for a caller that skips the
// gate, answering never — ahead of the cap, so Threshold and Wait
// agree on nonsense.
func nonFinite(pct float64) bool {
	return math.IsNaN(pct) || math.IsInf(pct, 0)
}

// Threshold is the tenure requirement at one instant: the
// friendlier of the percentage of guild lifetime and the absolute
// cap — min(pct·lifetime, cap), with cap 0 meaning no cap. This is
// the whole eligibility rule; tenure clears eligibility when it
// passes this number, and because the number only ever grows (the
// percentage leg grows with the guild, the cap never moves), a
// member who qualifies never un-qualifies. A NaN or infinite pct
// answers never, cap or no cap: the values convert to the
// indefinite integer, which every tenure clears.
func Threshold(pct float64, lifetime, maxWait time.Duration) time.Duration {
	if nonFinite(pct) {
		return never
	}
	if pct <= 0 {
		return 0
	}
	req := time.Duration(pct / 100 * float64(lifetime))
	if maxWait > 0 && req > maxWait {
		req = maxWait
	}
	return req
}

// Wait answers how long a member waits: the earliest tenure that
// clears Threshold, given the guild's lifetime has grown to
// join − genesis by the day they join. The percentage leg solves
// w = pct·(join − genesis)/(100 − pct); the cap bounds the answer.
// A NaN or infinite pct answers never, cap or no cap — the guard
// sits ahead of the cap so the answer agrees with Threshold's.
// This function is the property tests' instrument — the surfaces
// decide from Threshold alone.
func Wait(
	join, genesis time.Time,
	pct float64,
	maxWait time.Duration,
) time.Duration {
	if nonFinite(pct) {
		return never
	}
	if pct <= 0 {
		return 0
	}
	lag := join.Sub(genesis)
	if lag < 0 {
		lag = 0
	}
	var w time.Duration
	if pct >= 100 {
		// The percentage leg never clears: lifetime ≥ tenure, so
		// pct·lifetime ≥ tenure for every member but the one whose
		// join is genesis itself. The cap is the only way through.
		w = never
	} else {
		w = time.Duration(float64(lag) * pct / (100 - pct))
	}
	if maxWait > 0 && w > maxWait {
		w = maxWait
	}
	return w
}

// Guild is the fixed frame one decision reads against: who acts
// with the founder's prerogative, when the guild's ledger began,
// the instant of the decision, and the limits in force.
type Guild struct {
	Founder string
	Genesis time.Time
	Now     time.Time
	Limits  Limits
}

// Member is what a decision needs to know about its subject: the
// name, the join time the members table records, the elevation
// mark, and the standing answer (balance not past the fairness
// floor).
type Member struct {
	Name         string
	Joined       time.Time
	Elevated     bool
	GoodStanding bool
}

// MayDraft says whether the member may write a new invitation: nil
// grants, the error is the refusal the API and the account badge
// both show. The founder drafts without a gate — the guild's trust
// root mints member tokens unilaterally already, and their invitation
// self-executes.
func MayDraft(g Guild, m Member) error {
	if m.Name == g.Founder {
		return nil
	}
	return gated(g, m, g.Limits.SponsorPct, g.Limits.SponsorMaxWait,
		"draft invitations")
}

// MayCosign says whether the member may add the second signature to
// someone else's draft. The founder may cosign — the house rules
// steer them toward two-party invitations — but no gate applies to
// them.
func MayCosign(g Guild, m Member) error {
	if m.Name == g.Founder {
		return nil
	}
	return gated(g, m, g.Limits.CosignerPct, g.Limits.CosignerMaxWait,
		"cosign invitations")
}

func gated(
	g Guild,
	m Member,
	pct float64,
	maxWait time.Duration,
	what string,
) error {
	if !m.GoodStanding {
		return fmt.Errorf(
			"%s is past the fairness floor — settle the tab before you "+
				"can %s",
			m.Name, what,
		)
	}
	if m.Elevated {
		return nil
	}
	lifetime := g.Now.Sub(g.Genesis)
	if lifetime < 0 {
		lifetime = 0
	}
	threshold := Threshold(pct, lifetime, maxWait)
	tenure := g.Now.Sub(m.Joined)
	if tenure < threshold {
		return fmt.Errorf(
			"%s joined %s ago; %s needs %s of tenure (%g%% of the guild's "+
				"%s lifetime, capped at %s)",
			m.Name,
			round(tenure),
			what,
			round(threshold),
			pct,
			round(lifetime),
			capWord(maxWait),
		)
	}
	return nil
}

// DistinctCosigner refuses the rubber stamp: the cosigner must not
// be the sponsor. Every signature is a second voice; the founder's
// self-executing draft is the only one-signature invitation there
// is.
func DistinctCosigner(sponsor, member string) error {
	if member == sponsor {
		return fmt.Errorf(
			"the cosigner must be someone other than the sponsor — an " +
				"invitation is two members' word",
		)
	}
	return nil
}

// ValidEmail says whether the string can travel as a mailbox: one
// @, no whitespace or control characters on either side, and both
// halves present. The attestation carries the address, the mail's
// To header carries it again, and a line break in either is an
// injection, not a typo — the draft refuses it before anything
// records or sends it.
func ValidEmail(s string) bool {
	local, domain, ok := strings.Cut(s, "@")
	if !ok || local == "" || domain == "" || strings.Contains(domain, "@") {
		return false
	}
	for _, r := range s {
		if r <= ' ' || r == 0x7f {
			return false
		}
	}
	return true
}

// SelfExecutes says whether this sponsor's draft mints without a
// cosign: the founder's alone.
func SelfExecutes(founder, sponsor string) bool {
	return founder != "" && sponsor == founder
}

// GuildFull is the member cap's refusal (#280): the guild holds
// its size cap and no more invitations land until a slot opens.
// The sentence carries the number, and the surfaces classify by
// type — the draft answers 403, the redeem answers 409 and keeps
// the code live, the tab badge carries the sentence as the invite
// no's reason, and the signup seam wraps it as its own kind. A
// store fault is not this: the seam tells them apart.
type GuildFull struct{ Cap int }

func (e *GuildFull) Error() string {
	return fmt.Sprintf(
		"the guild is closed at %d members — a slot must open (a "+
			"disable frees one) before another invitation is offered",
		e.Cap,
	)
}

// MayAdmit says whether the guild may take one more member: nil
// grants, the error is the refusal the draft, the tab badge, and
// the mint's backstop all show. members is the enabled member
// count — disabled members free their slots (#186), and the common
// box was never one. The cap is a capacity rule, not a trust rule:
// it binds everyone, the founder included. 0 means no cap.
func MayAdmit(g Guild, members int) error {
	cap := g.Limits.MaxMembers
	if cap <= 0 || members < cap {
		return nil
	}
	return &GuildFull{Cap: cap}
}

func round(d time.Duration) string {
	switch {
	case d >= 30*24*time.Hour:
		return fmt.Sprintf("%.1f months", d.Hours()/(24*30.4))
	case d >= 7*24*time.Hour:
		return fmt.Sprintf("%.1f weeks", d.Hours()/168)
	case d >= 24*time.Hour:
		return fmt.Sprintf("%.1f days", d.Hours()/24)
	case d >= time.Hour:
		return fmt.Sprintf("%.1f hours", d.Hours())
	default:
		return d.Round(time.Second).String()
	}
}

func capWord(maxWait time.Duration) string {
	if maxWait <= 0 {
		return "none"
	}
	return round(maxWait)
}
