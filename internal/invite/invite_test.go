package invite

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// base is a test guild: genesis at a fixed instant, the sane
// defaults the flags carry.
func base() (Guild, Limits) {
	l := Limits{
		SponsorPct: 10, CosignerPct: 50,
		SponsorMaxWait:  90 * 24 * time.Hour,
		CosignerMaxWait: 180 * 24 * time.Hour,
	}
	return Guild{
		Founder: "founder",
		Genesis: time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC),
		Now:     time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC),
		Limits:  l,
	}, l
}

// member builds a subject with the common shape.
func member(name string, joined time.Time) Member {
	return Member{Name: name, Joined: joined, GoodStanding: true}
}

// TestThresholdPinsTheRule checks the arithmetic the docs promise:
// the requirement is the friendlier of the percentage leg and the
// cap.
func TestThresholdPinsTheRule(t *testing.T) {
	year := 365 * 24 * time.Hour
	day := 24 * time.Hour
	for name, tc := range map[string]struct {
		pct      float64
		lifetime time.Duration
		maxWait  time.Duration
		want     time.Duration
	}{
		"pct under the cap": {10, year, 90 * day, 36.5 * 24 * time.Hour},
		"cap binds":         {50, year, 90 * day, 90 * day},
		"no cap, pure pct":  {50, year, 0, 182.5 * 24 * time.Hour},
		"zero pct admits":   {0, year, 90 * day, 0},
		"young guild":       {10, 30 * day, 90 * day, 3 * day},
	} {
		if got := Threshold(tc.pct, tc.lifetime, tc.maxWait); got != tc.want {
			t.Errorf("%s: Threshold(%g, %s, %s) = %s, want %s",
				name, tc.pct, tc.lifetime, tc.maxWait, got, tc.want)
		}
	}
}

// TestNoOneWaitsLongerThanTheCap pins the issue's first property:
// whatever the percentage says, no member at any join time waits
// longer than the cap — the percentage can only make the wait
// earlier, never later.
func TestNoOneWaitsLongerThanTheCap(t *testing.T) {
	genesis := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	day := 24 * time.Hour
	for _, pct := range []float64{10, 33, 50, 75, 99, 100} {
		for _, capWait := range []time.Duration{
			30 * day, 90 * day, 180 * day,
		} {
			for joins := 0; joins <= 4000; joins += 7 {
				join := genesis.Add(time.Duration(joins) * day)
				w := Wait(join, genesis, pct, capWait)
				if w > capWait {
					t.Fatalf(
						"pct %g cap %s join %s: wait %s exceeds the cap",
						pct, capWait, join.Format("2006-01-02"), w,
					)
				}
			}
		}
	}
}

// TestPercentageOnlyShortensTheWait pins the second property: with
// the cap fixed, the wait under any percentage is at most the wait
// under 100% (the cap itself), and the wait is monotonic — later
// joiners never wait less, so the seniority gradient survives.
func TestPercentageOnlyShortensTheWait(t *testing.T) {
	genesis := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	day := 24 * time.Hour
	capWait := 90 * day
	prev := time.Duration(0)
	for joins := 0; joins <= 2000; joins++ {
		join := genesis.Add(time.Duration(joins) * day)
		w := Wait(join, genesis, 10, capWait)
		if w < prev {
			t.Fatalf("join +%d days: wait went from %s to %s — not monotonic",
				joins, prev, w)
		}
		prev = w
		if full := Wait(join, genesis, 100, capWait); w > full {
			t.Fatalf("join +%d days: 10%% wait %s exceeds the 100%% wait %s",
				joins, w, full)
		}
	}
}

// TestWaitVsThreshold cross-checks the two functions: after waiting
// exactly Wait's answer, the member's tenure clears Threshold as
// the guild stands at that future instant.
func TestWaitVsThreshold(t *testing.T) {
	genesis := time.Date(2024, 6, 1, 0, 0, 0, 0, time.UTC)
	day := 24 * time.Hour
	for _, pct := range []float64{10, 50} {
		for _, capWait := range []time.Duration{90 * day, 0} {
			for joins := 0; joins <= 200; joins += 13 {
				join := genesis.Add(time.Duration(joins) * day)
				w := Wait(join, genesis, pct, capWait)
				at := join.Add(w)
				if got := Threshold(
					pct, at.Sub(genesis), capWait,
				); at.Sub(join) < got {
					t.Fatalf("pct %g cap %s join +%dd: tenure %s does not "+
						"clear threshold %s", pct, capWait, joins, w, got)
				}
			}
		}
	}
}

// TestMayDraft pins the draft gate: below the percentage is
// refused, the cap admits early members in an old guild, an
// elevated member drafts the day the mark lands, a member past the
// fairness floor is refused regardless of tenure, and the founder
// drafts without a gate.
func TestMayDraft(t *testing.T) {
	g, _ := base()
	// The guild is one year old; 10% of that is ~36.5 days.
	tenured := member("tenured", g.Genesis.Add(40*24*time.Hour))
	if err := MayDraft(g, tenured); err != nil {
		t.Fatalf("40d tenure refused: %v", err)
	}
	fresh := member("fresh", g.Now.Add(-20*24*time.Hour))
	if err := MayDraft(g, fresh); err == nil {
		t.Fatal("20d tenure was admitted to draft")
	}
	young := member("young", g.Now.Add(-10*24*time.Hour))
	young.Elevated = true
	if err := MayDraft(g, young); err != nil {
		t.Fatalf("elevated member refused to draft: %v", err)
	}
	broke := member("broke", g.Genesis.Add(200*24*time.Hour))
	broke.GoodStanding = false
	if err := MayDraft(g, broke); err == nil ||
		!strings.Contains(err.Error(), "fairness floor") {
		t.Fatalf("out-of-standing member = %v; want the floor refusal", err)
	}
	if err := MayDraft(g, member("founder", g.Now)); err != nil {
		t.Fatalf("founder refused to draft: %v", err)
	}
}

// TestMayCosign pins the cosign gate at its own threshold, and the
// distinctness rule: sponsor and cosigner are two members.
func TestMayCosign(t *testing.T) {
	g, l := base()
	// The threshold is the friendlier leg: 50%% of a 1-year guild is
	// ~182.5d, the 180d cap binds first.
	half := member("half", g.Now.Add(-181*24*time.Hour))
	if err := MayCosign(g, half); err != nil {
		t.Fatalf("181d tenure refused to cosign: %v", err)
	}
	under := member("under", g.Now.Add(-179*24*time.Hour))
	if err := MayCosign(g, under); err == nil {
		t.Fatalf("179d tenure was admitted to cosign (the cap %s binds "+
			"first and wants 180d)", l.CosignerMaxWait)
	}
	if err := DistinctCosigner("ada", "ada"); err == nil {
		t.Fatal("sponsor self-cosign was accepted")
	}
	if err := DistinctCosigner("ada", "brin"); err != nil {
		t.Fatalf("distinct cosigner refused: %v", err)
	}
	if !SelfExecutes("founder", "founder") {
		t.Fatal("the founder's draft must self-execute")
	}
	if SelfExecutes("founder", "ada") ||
		SelfExecutes("", "founder") {
		t.Fatal("self-execution leaked past the founder")
	}
}

// TestOldGuildCapAdmits pins the cap's purpose with the issue's own
// scenario: a member of a very old guild would wait decades at a
// bare percentage, and the cap is what keeps the cosigner pool
// alive.
func TestOldGuildCapAdmits(t *testing.T) {
	g, _ := base()
	old := time.Date(2044, 1, 1, 0, 0, 0, 0, time.UTC) // 20 years in
	g.Now = old
	join := g.Now.Add(-181 * 24 * time.Hour)
	m := member("newcomer", join)
	if err := MayCosign(g, m); err != nil {
		t.Fatalf("20-year-old guild refused a 181d member: %v", err)
	}
	// Without the cap the same member would need 50% of 20 years.
	g.Limits.CosignerMaxWait = 0
	if err := MayCosign(g, m); err == nil {
		t.Fatal("capless old guild admitted a 181d cosigner")
	}
}

// TestValidate pins the flag gate: percentages live in (0, 100],
// caps are zero or positive, and the member cap is zero or
// positive.
func TestValidate(t *testing.T) {
	for name, l := range map[string]Limits{
		"sane defaults": {
			SponsorPct: 10, CosignerPct: 50,
			SponsorMaxWait:  90 * 24 * time.Hour,
			CosignerMaxWait: 180 * 24 * time.Hour,
		},
		"caps disabled": {
			SponsorPct: 10, CosignerPct: 50,
		},
		"member cap set": {
			SponsorPct: 10, CosignerPct: 50, MaxMembers: 20,
		},
	} {
		if err := l.Validate(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, l := range map[string]Limits{
		"zero pct": {SponsorPct: 0, CosignerPct: 50},
		"over pct": {SponsorPct: 10, CosignerPct: 101},
		"negative cap": {
			SponsorPct: 10, CosignerPct: 50,
			SponsorMaxWait: -time.Hour,
		},
		"negative member cap": {
			SponsorPct: 10, CosignerPct: 50, MaxMembers: -1,
		},
	} {
		if err := l.Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// TestMayAdmit pins the size cap (#280): the gate is pure, the
// sentence carries the number, and the cap binds everyone — the
// founder's name is no exception, because this is a capacity rule,
// not a trust rule.
func TestMayAdmit(t *testing.T) {
	g, _ := base()
	g.Limits.MaxMembers = 3
	// Under the cap: every count below it admits.
	for _, members := range []int{0, 1, 2} {
		if err := MayAdmit(g, members); err != nil {
			t.Fatalf("%d members under a cap of 3 refused: %v",
				members, err)
		}
	}
	// At the cap: the refusal, with the number in it.
	err := MayAdmit(g, 3)
	if err == nil {
		t.Fatal("a full guild was admitted one more member")
	}
	var full *GuildFull
	if !errors.As(err, &full) || full.Cap != 3 {
		t.Fatalf("refusal = %v; want the GuildFull typed refusal", err)
	}
	if !strings.Contains(err.Error(), "3 members") {
		t.Errorf("refusal %q lacks the cap's number", err)
	}
	// Past the cap the same sentence holds — the count cannot
	// outrun the gate.
	if err := MayAdmit(g, 9); err == nil ||
		!strings.Contains(err.Error(), "3 members") {
		t.Errorf("past-cap guild = %v; want the same refusal", err)
	}
	// No cap: every count admits.
	g.Limits.MaxMembers = 0
	if err := MayAdmit(g, 10000); err != nil {
		t.Fatalf("capless guild refused: %v", err)
	}
}

// TestCodes pins the code's shape and its randomness: every minted
// code validates, and a thousand mints never repeat.
func TestCodes(t *testing.T) {
	seen := make(map[string]bool, 1000)
	for i := 0; i < 1000; i++ {
		c, err := NewCode()
		if err != nil {
			t.Fatalf("NewCode: %v", err)
		}
		if !ValidCode(c) {
			t.Fatalf("minted %q; not the pinned shape", c)
		}
		if seen[c] {
			t.Fatalf("minted %q twice in %d draws", c, i+1)
		}
		seen[c] = true
	}
	for _, bad := range []string{
		"", "inv_", "inv_0AAAAAAAAA", "inv_ILOAAAAAAAA",
		"inv_lowercase", "ABCD-1234", "inv_AAAAAAAAAAA",
	} {
		if ValidCode(bad) {
			t.Errorf("ValidCode(%q) accepted", bad)
		}
	}
}

// TestMail pins the envelope: the names, the reason, the URL, the
// expiry — and the founder's self-executed wording, which never
// prints the founder twice.
func TestMail(t *testing.T) {
	expires := time.Date(2025, 7, 4, 0, 0, 0, 0, time.UTC)
	subject, body := Mail(
		"test guild", "cy", "ada", "brin", "climbing partner",
		"http://127.0.0.1:8080/invite/inv_ABCDEFGHIJ", "", expires,
	)
	if subject == "" || !strings.Contains(subject, "test guild") {
		t.Fatalf("subject = %q", subject)
	}
	for _, want := range []string{
		"ada", "brin", "climbing partner",
		"http://127.0.0.1:8080/invite/inv_ABCDEFGHIJ",
		"4 July 2025",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("body lacks %q:\n%s", want, body)
		}
	}
	if !strings.Contains(body, "vouched") {
		t.Errorf("two-party body says nothing of the vouch:\n%s", body)
	}
	_, selfBody := Mail(
		"test guild", "cy", "founder", "founder", "my brother",
		"http://127.0.0.1:8080/invite/inv_ABCDEFGHIJ", "", expires,
	)
	if strings.Contains(selfBody, "vouched") ||
		!strings.Contains(selfBody, "founder — invited you directly") {
		t.Errorf("self-executed body wording wrong:\n%s", selfBody)
	}
}

// TestMailCarriesTheAgentBlock pins the recipe pointer (#148): the
// mail carries the canonical recipe URL and the paste-ready block
// with the member's one human step — never the recipe itself. An
// empty recipe URL ships no block, and no copy of the recipe moves
// through the mail.
func TestMailCarriesTheAgentBlock(t *testing.T) {
	expires := time.Date(2025, 7, 4, 0, 0, 0, 0, time.UTC)
	_, body := Mail(
		"test guild", "cy", "ada", "ada", "climbing partner",
		"http://g.example/invite/inv_ABCDEFGHIJ",
		"http://g.example/guild-recipe",
		expires,
	)
	for _, want := range []string{
		"http://g.example/guild-recipe",
		"Ask me for the engine URL",
		"guild attach --engine-url",
		"http://g.example/release/guild-<goos>-<goarch>.tar.gz",
		"SHA256SUMS",
		"tar -xzf",
		"sudo ./guild attach",
		"--hall http://g.example",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("body lacks %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "setup probe") {
		t.Errorf("the mail carries recipe steps, not the pointer:\n%s", body)
	}
	_, plain := Mail(
		"test guild", "cy", "ada", "ada", "climbing partner",
		"http://g.example/invite/inv_ABCDEFGHIJ", "", expires,
	)
	if strings.Contains(plain, "guild.sh") {
		t.Errorf("no recipe URL, yet the mail names the install:\n%s", plain)
	}
}

// TestEmailValidation pins the draft's address gate: one @, no
// whitespace or control characters, both halves present. A line
// break in the address is an injection attempt, not a typo.
func TestEmailValidation(t *testing.T) {
	for _, ok := range []string{
		"cy@example.com", "a@b", "first.last@sub.domain.example",
	} {
		if !ValidEmail(ok) {
			t.Errorf("ValidEmail(%q) refused", ok)
		}
	}
	for _, bad := range []string{
		"", "@", "a@", "@b", "a@b@c", "a b@example.com",
		"a\r\nBcc: x@y", "a@example.com\n", "\ta@b", "a@b\x7f",
	} {
		if ValidEmail(bad) {
			t.Errorf("ValidEmail(%q) accepted", bad)
		}
	}
}

// TestEligibilityNeverRevokes pins the third property: once a
// member is eligible at some instant, they stay eligible at every
// later instant — the requirement grows at pct/100 per tick while
// tenure grows at 1.
func TestEligibilityNeverRevokes(t *testing.T) {
	for _, pct := range []float64{10, 50, 99} {
		genesis := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
		day := 24 * time.Hour
		for _, capWait := range []time.Duration{90 * day, 0} {
			join := genesis.Add(10 * day)
			granted := false
			for tick := 0; tick < 3000; tick++ {
				now := genesis.Add(time.Duration(tick) * day)
				tenure := now.Sub(join)
				req := Threshold(pct, now.Sub(genesis), capWait)
				if tenure >= req {
					granted = true
				} else if granted {
					t.Fatalf("pct %g cap %s: eligibility revoked at +%dd",
						pct, capWait, tick)
				}
			}
			if !granted {
				t.Fatalf("pct %g cap %s: never eligible across 3000 days",
					pct, capWait)
			}
		}
	}
}
