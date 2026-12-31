package invite

import (
	"errors"
	"math"
	"strings"
	"sync"
	"testing"
	"time"
)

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

func member(name string, joined time.Time) Member {
	return Member{Name: name, Joined: joined, GoodStanding: true}
}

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

func TestMayDraft(t *testing.T) {
	g, _ := base()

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

func TestMayCosign(t *testing.T) {
	g, l := base()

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

func TestOldGuildCapAdmits(t *testing.T) {
	g, _ := base()
	old := time.Date(2044, 1, 1, 0, 0, 0, 0, time.UTC)
	g.Now = old
	join := g.Now.Add(-181 * 24 * time.Hour)
	m := member("newcomer", join)
	if err := MayCosign(g, m); err != nil {
		t.Fatalf("20-year-old guild refused a 181d member: %v", err)
	}

	g.Limits.CosignerMaxWait = 0
	if err := MayCosign(g, m); err == nil {
		t.Fatal("capless old guild admitted a 181d cosigner")
	}
}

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
		// NaN passes no comparison: without the outright refusal it
		// slips the range check and the tenure gate opens for
		// everyone. The infinities are refused with it.
		"nan sponsor pct":  {SponsorPct: math.NaN(), CosignerPct: 50},
		"nan cosigner pct": {SponsorPct: 10, CosignerPct: math.NaN()},
		"infinite pct":     {SponsorPct: math.Inf(1), CosignerPct: 50},
		"negative infinite pct": {
			SponsorPct: math.Inf(-1), CosignerPct: 50,
		},
	} {
		if err := l.Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestMayAdmit(t *testing.T) {
	g, _ := base()
	g.Limits.MaxMembers = 3

	for _, members := range []int{0, 1, 2} {
		if err := MayAdmit(g, members); err != nil {
			t.Fatalf("%d members under a cap of 3 refused: %v",
				members, err)
		}
	}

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

	var pastFull *GuildFull
	if err := MayAdmit(g, 9); err == nil ||
		!errors.As(err, &pastFull) || pastFull.Cap != 3 {
		t.Errorf("past-cap guild = %v; want the same refusal", err)
	}

	g.Limits.MaxMembers = 0
	if err := MayAdmit(g, 10000); err != nil {
		t.Fatalf("capless guild refused: %v", err)
	}
}

func TestCodes(t *testing.T) {
	seen := make(map[string]bool, 1000)
	inPool := func(r rune) bool {
		return strings.ContainsRune(alphabet, r)
	}
	for i := 0; i < 1000; i++ {
		c, err := NewCode()
		if err != nil {
			t.Fatalf("NewCode: %v", err)
		}
		if !ValidCode(c) {
			t.Fatalf("minted %q; not the pinned shape", c)
		}
		// The check's class and the mint's pool are one string, so
		// a minted code's every character is drawn from the pool —
		// the property the L drift broke before the class was built
		// from the alphabet itself.
		for _, r := range c[len("inv_"):] {
			if !inPool(r) {
				t.Fatalf("minted %q; %q is outside the alphabet", c, r)
			}
		}
		if seen[c] {
			t.Fatalf("minted %q twice in %d draws", c, i+1)
		}
		seen[c] = true
	}
	for _, bad := range []string{
		"", "inv_", "inv_0AAAAAAAAA", "inv_ILOAAAAAAAA",
		"inv_lowercase", "ABCD-1234", "inv_AAAAAAAAAAA",
		// L sits inside the old check's J-N range while the mint
		// never draws it: a code carrying it is not the minted shape,
		// wherever in the body it lands.
		"inv_L2345678AB", "inv_23L56789AB", "inv_2345678ABL",
	} {
		if ValidCode(bad) {
			t.Errorf("ValidCode(%q) accepted", bad)
		}
	}
	// The shape's class is the alphabet interpolated raw: a regex
	// metacharacter in the pool would silently change the class's
	// meaning, so the pool carries none.
	if strings.ContainsAny(alphabet, `]\-^\`) {
		t.Fatalf("alphabet %q carries a class metacharacter", alphabet)
	}
}

// TestNonFinitePercentagesFailClosed pins the local guards: the
// Validate gate refuses NaN and the infinities at the flags, and
// the pure functions hold the same line for a caller that skips
// the gate. A non-finite percentage converts to the indefinite
// integer, the threshold every tenure clears — the guards answer
// the never no tenure reaches instead, cap or no cap, and the two
// functions agree on it.
func TestNonFinitePercentagesFailClosed(t *testing.T) {
	year := 365 * 24 * time.Hour
	maxWait := 90 * 24 * time.Hour
	nonFinite := []float64{
		math.NaN(), math.Inf(1), math.Inf(-1),
	}
	for _, pct := range nonFinite {
		if th := Threshold(pct, year, 0); th != never {
			t.Fatalf("Threshold(%g) = %s; want the never answer", pct, th)
		}
		// The guard sits ahead of the cap: the never answer is not
		// clamped into a wait a member can sit out.
		if th := Threshold(pct, year, maxWait); th != never {
			t.Fatalf("Threshold(%g, capped) = %s; want never", pct, th)
		}
		g := Guild{
			Genesis: time.Now().Add(-year), Now: time.Now(),
			Limits: Limits{SponsorPct: pct},
		}
		first := Member{
			Name: "first", Joined: g.Genesis, GoodStanding: true,
		}
		if err := MayDraft(g, first); err == nil {
			t.Fatalf("a %g percentage admitted the guild's first member", pct)
		}
		if w := Wait(g.Now, g.Genesis, pct, 0); w != never {
			t.Fatalf("Wait(%g) = %s; want the never answer", pct, w)
		}
		if w := Wait(g.Now, g.Genesis, pct, maxWait); w != never {
			t.Fatalf("Wait(%g, capped) = %s; want never, not the cap", pct, w)
		}
	}
}

// TestNewCodeConcurrentMints pins the mint under concurrent
// callers: the draws are independent CSPRNG reads, so parallel
// mints never produce one code twice and never leave the pinned
// shape — the collision the invitations table's unique index
// backstops, held off by the mint's own width.
func TestNewCodeConcurrentMints(t *testing.T) {
	const workers, each = 16, 128
	got := make(chan string, workers*each)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < each; j++ {
				c, err := NewCode()
				if err != nil {
					t.Errorf("NewCode: %v", err)
					return
				}
				got <- c
			}
		}()
	}
	wg.Wait()
	close(got)
	seen := make(map[string]bool, workers*each)
	for c := range got {
		if !ValidCode(c) {
			t.Fatalf("minted %q; not the pinned shape", c)
		}
		if seen[c] {
			t.Fatalf("concurrent mints drew %q twice", c)
		}
		seen[c] = true
	}
	if len(seen) != workers*each {
		t.Fatalf("collected %d codes; want %d", len(seen), workers*each)
	}
}

func TestMail(t *testing.T) {
	expires := time.Date(2025, 7, 4, 0, 0, 0, 0, time.UTC)
	subject, body := Mail(
		"test guild", "cy", "ada", "brin", "climbing partner",
		"http://127.0.0.1:8080/invite/inv_ABCDEFGHIJ",
		"http://127.0.0.1:8080/guild-recipe", expires,
	)
	if subject == "" || !strings.Contains(subject, "test guild") {
		t.Fatalf("subject = %q", subject)
	}
	for _, want := range []string{
		"ada", "brin", "climbing partner",
		"http://127.0.0.1:8080/invite/inv_ABCDEFGHIJ",
		"http://127.0.0.1:8080/guild-recipe",
		"agent recipe",
		"The guild's docs live at:",
		"https://mcdonc.github.io/inferguild/",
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
		"http://127.0.0.1:8080/invite/inv_ABCDEFGHIJ",
		"http://127.0.0.1:8080/guild-recipe", expires,
	)
	if strings.Contains(selfBody, "vouched") ||
		!strings.Contains(selfBody, "founder — invited you directly") {
		t.Errorf("self-executed body wording wrong:\n%s", selfBody)
	}
}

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

func TestWaitEdgeInputs(t *testing.T) {
	genesis := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if w := Wait(genesis.Add(time.Hour), genesis, 0, time.Hour); w != 0 {
		t.Errorf("Wait(pct 0) = %v, want 0", w)
	}
	if w := Wait(genesis, genesis.Add(time.Hour), 50, time.Hour); w != 0 {
		t.Errorf("Wait(join before genesis) = %v, want 0", w)
	}
	w := Wait(genesis.Add(time.Hour), genesis, math.Inf(1), time.Hour)
	if w != never {
		t.Errorf("Wait(non-finite pct) = %v, want never", w)
	}
}

func TestRoundWords(t *testing.T) {
	for _, tc := range []struct {
		d    time.Duration
		want string
	}{
		{30 * 24 * time.Hour, "1.0 months"},
		{7 * 24 * time.Hour, "1.0 weeks"},
		{26 * time.Hour, "1.1 days"},
		{90 * time.Minute, "1.5 hours"},
		{90 * time.Second, "1m30s"},
	} {
		if got := round(tc.d); got != tc.want {
			t.Errorf("round(%v) = %q, want %q", tc.d, got, tc.want)
		}
	}
}

func TestGatedLifetimeBelowZero(t *testing.T) {
	g := Guild{
		Genesis: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		Now:     time.Date(2025, 12, 31, 0, 0, 0, 0, time.UTC),
	}
	m := Member{Joined: g.Genesis, GoodStanding: true}
	if err := gated(g, m, 100, time.Hour, "draft invitations"); err == nil {
		t.Fatal("a gated draft passed with a negative lifetime")
	}
}
