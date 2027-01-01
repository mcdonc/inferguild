package main

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/foyer"
	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/identity"
	"github.com/mcdonc/inferguild/internal/invite"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/mail"
	"github.com/mcdonc/inferguild/internal/membertoken"
	"github.com/mcdonc/inferguild/internal/testutil"
)

// fakeSender records what the mint sent; fail makes every Send
// fail (the dead relay). The send rides the mint's own goroutine
// (#323), so every field is locked: reads go through callCount,
// snapshot, or waitCalls.
type fakeSender struct {
	mu      sync.Mutex
	to      []string
	subject string
	body    string
	calls   int
	fail    error
}

func (f *fakeSender) Send(to, subject, body string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.fail != nil {
		return f.fail
	}
	f.to = append(f.to, to)
	f.subject = subject
	f.body = body
	return nil
}

func (f *fakeSender) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func (f *fakeSender) snapshot() (to []string, subject, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.to, f.subject, f.body
}

// waitCalls blocks until the sender has taken at least one send.
// A call count read right after the handler returns is a race, not
// a fact: the mint's send rides its own goroutine (#323). The
// timeout is fatal with the count reached, the state a slow
// runner needs to see.
func (f *fakeSender) waitCalls(t *testing.T) {
	t.Helper()
	if !testutil.WaitUntil(5*time.Second, func() bool {
		return f.callCount() >= 1
	}) {
		t.Fatalf("sender took %d sends; want 1", f.callCount())
	}
}

func inviteHall(
	t *testing.T,
	limits invite.Limits,
	founder string,
	sender mail.Sender,
	members ...string,
) (*httptest.Server, *ledger.Store, map[string]string) {
	t.Helper()
	return inviteHallLog(t, limits, founder, sender,
		slog.New(slog.NewTextHandler(io.Discard, nil)), members...)
}

func inviteHallLog(
	t *testing.T,
	limits invite.Limits,
	founder string,
	sender mail.Sender,
	log *slog.Logger,
	members ...string,
) (*httptest.Server, *ledger.Store, map[string]string) {
	t.Helper()
	mux, led, keyBy := inviteMux(
		t, limits, founder, sender, nil, log, members...,
	)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, led, keyBy
}

// inviteMux builds the invitation hall's surfaces the way runServer
// wires them — a fresh ledger, a key store with one key per member,
// the foyer pages with the real lookup, and the invitation routes —
// and hands back the composed handler without serving it.
// inviteHallLog serves it over httptest. The non-blocking retry
// test serves it on a raw listener instead (#323): httptest's Close
// waits on active connections, and a synchronous deliver would
// block its handler for the whole retry budget — a cleanup that
// joined it would hang the test until Go's timeout.
func inviteMux(
	t *testing.T,
	limits invite.Limits,
	founder string,
	sender mail.Sender,
	cosign *cosignMail,
	log *slog.Logger,
	members ...string,
) (http.Handler, *ledger.Store, map[string]string) {
	ctx := context.Background()
	t.Helper()
	led, err := ledger.Open(ctx, filepath.Join(t.TempDir(), "ledger.db"))
	if err != nil {
		t.Fatalf("ledger.Open: %v", err)
	}
	t.Cleanup(func() { _ = led.Close() })
	memberTokensPath := filepath.Join(t.TempDir(), "member-tokens.json")
	memberTokens, err := membertoken.CreateFile(memberTokensPath)
	if err != nil {
		t.Fatalf("membertoken.CreateFile: %v", err)
	}
	t.Cleanup(func() { _ = os.Remove(memberTokensPath) })
	keyBy := map[string]string{}
	for _, m := range members {
		if err := led.EnsureMember(ctx, m); err != nil {
			t.Fatalf("EnsureMember(%s): %v", m, err)
		}
		k, err := memberTokens.Issue(ctx, m)
		if err != nil {
			t.Fatalf("Issue(%s): %v", m, err)
		}
		keyBy[m] = k
	}
	waitTenureGate(t, led, limits, members...)
	// releases: true models the hall with a release set — the one
	// whose invite mail carries the recipe pointer (#482). The
	// channel-less hall's mail is pinned separately, in
	// TestInviteMailNoReleaseChannel.
	isurf := &inviteSurface{
		memberTokens: memberTokens, led: led, base: "http://hall.example",
		guild: "Longhall", limits: limits, founder: founder,
		sender: sender, log: log, floorDefault: -100,
		senders: newMailSenders(log), releases: true, cosign: cosign,
	}
	mux := http.NewServeMux()
	mountInvitationRoutes(mux, isurf)
	f := &foyer.Surface{
		Name: "Longhall", Origin: "http://hall.example",
		InviteLookup: inviteLookupOf(led, log),
		Signup:       signupOf(isurf),
	}
	mountFoyerSurface(mux, f, "")
	tokensPath := filepath.Join(t.TempDir(), "tokens.json")
	if err := os.WriteFile(tokensPath, []byte("{}"), 0o600); err != nil {
		t.Fatalf("seed tokens file: %v", err)
	}
	nodes, err := identity.OpenFile(tokensPath)
	if err != nil {
		t.Fatalf("identity.OpenFile: %v", err)
	}
	mountAccountSurface(
		mux, nodes, led, hub.New(hub.Config{}), -100, log,
	)
	msurf := memberWiringOf(memberTokens, nil, led,
		founder, -100, isurf.badgesOf, 0, nil, log)
	mountMemberRoutes(mux, msurf)
	return mux, led, keyBy
}

// waitTenureGate waits out the fixture's fresh-hall window (#485).
// The tenure gate is a percentage of the hall's lifetime at request
// time, and these members were born microseconds after the ledger
// opened. Under load the setup window stretches, and a fresh
// member's tenure can land below a fresh hall's percentage — a race
// a real guild never sees, because members join guilds that are
// already old. The wait ends once every member's tenure clears the
// gate. It then never refuses again: tenure outruns the growing
// threshold, so a member who qualifies never un-qualifies.
//
// Both gate legs are waited on, each against its own percentage and
// cap, and a member's tenure must clear every leg the fixture means
// to pass. A leg is waited when its percentage is in (0, 100): its
// threshold grows slower than tenure, so the wait ends and the leg
// never refuses that member again. A leg at 100 or above is
// skipped — its refusal is the point, and on a fresh hall it
// refuses everyone, because no member's tenure reaches the guild's
// lifetime. A leg at 0 never refuses. NaN skips like the rest: it
// refuses everything, and no wait can end it.
func waitTenureGate(
	t *testing.T,
	led *ledger.Store,
	limits invite.Limits,
	members ...string,
) {
	t.Helper()
	type leg struct {
		pct     float64
		maxWait time.Duration
	}
	var legs []leg
	for _, l := range []leg{
		{limits.SponsorPct, limits.SponsorMaxWait},
		{limits.CosignerPct, limits.CosignerMaxWait},
	} {
		if l.pct > 0 && l.pct < 100 {
			legs = append(legs, l)
		}
	}
	if len(legs) == 0 {
		return
	}
	ctx := context.Background()
	genesis, err := led.Genesis(ctx)
	if err != nil {
		t.Fatalf("Genesis: %v", err)
	}
	testutil.Poll(
		t,
		"the fixture's members to clear the tenure gate",
		5*time.Second,
		func() bool {
			tenured := true
			for _, m := range members {
				joined, _, ok, err := led.MemberFacts(ctx, m)
				if err != nil {
					t.Fatalf("MemberFacts(%s): %v", m, err)
				}
				if !ok {
					t.Fatalf("MemberFacts(%s): no such member", m)
				}
				tenure := time.Since(joined)
				lifetime := time.Since(genesis)
				for _, l := range legs {
					if tenure < invite.Threshold(
						l.pct, lifetime, l.maxWait,
					) {
						tenured = false
						break
					}
				}
				if !tenured {
					break
				}
			}
			return tenured
		},
	)
}

func generous() invite.Limits {
	return invite.Limits{
		SponsorPct: 10, CosignerPct: 10,
		SponsorMaxWait:  90 * 24 * time.Hour,
		CosignerMaxWait: 180 * 24 * time.Hour,
	}
}

func strict() invite.Limits {
	return invite.Limits{
		SponsorPct: 100, CosignerPct: 100,
		SponsorMaxWait: 0, CosignerMaxWait: 0,
	}
}

func inviteDo(
	t *testing.T, srv *httptest.Server, key, method, path, body string,
) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}

	req.Header.Set("Accept", "text/html,application/xhtml+xml")
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(b)
}
