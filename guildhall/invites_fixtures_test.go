package main

// The invitation surfaces' shared test fixtures: fakeSender and
// its waiting helpers, the hall builders (inviteHall, inviteHallLog,
// inviteMux), the rulebook's two limit shapes, and inviteDo — the
// authenticated call the invitation tests drive. They serve
// invites_test.go, invites_mail_test.go, and invites_retry_test.go
// (one package, three files).

import (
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

// callCount reports how many sends the sender has taken.
func (f *fakeSender) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// snapshot reads the recorded recipients and body.
func (f *fakeSender) snapshot() (to []string, subject, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.to, f.subject, f.body
}

// waitCalls blocks until the sender has taken at least n sends. A
// call count read right after the handler returns is a race, not
// a fact: the mint's send rides its own goroutine (#323).
func (f *fakeSender) waitCalls(t *testing.T, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if f.callCount() >= n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("sender took %d sends; want %d",
				f.callCount(), n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// inviteHall boots the surfaces the way runServer wires them: a
// fresh ledger, a key store with one key per member, the foyer
// pages with the real lookup, and the invitation routes. Returns
// the server, the store, and a member → key map.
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

// inviteHallLog is inviteHall with the hall's logger under the
// test's hand — the mail lanes read the log to pin its lines.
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
		t, limits, founder, sender, log, members...,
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
	log *slog.Logger,
	members ...string,
) (http.Handler, *ledger.Store, map[string]string) {
	t.Helper()
	led, err := ledger.Open(filepath.Join(t.TempDir(), "ledger.db"))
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
		if err := led.EnsureMember(m); err != nil {
			t.Fatalf("EnsureMember(%s): %v", m, err)
		}
		k, err := memberTokens.Issue(m)
		if err != nil {
			t.Fatalf("Issue(%s): %v", m, err)
		}
		keyBy[m] = k
	}
	// The tenure gate is a percentage of the hall's lifetime at
	// request time, and these members were born microseconds after
	// the ledger opened. Under load the setup window stretches, and
	// a fresh member's tenure can land below a fresh hall's
	// percentage — a race a real guild never sees, because members
	// join guilds that are already old. Wait the window out: the
	// percentage gate clears deterministically once the hall is old
	// enough. Strict halls (a percentage at 100) skip the wait —
	// their tenure refusal is the point, and it holds forever:
	// no member's tenure outruns a threshold equal to the guild's
	// whole life.
	if pct := limits.SponsorPct; pct > 0 && pct < 100 {
		if limits.CosignerPct > pct {
			pct = limits.CosignerPct
		}
		genesis, err := led.Genesis()
		if err != nil {
			t.Fatalf("Genesis: %v", err)
		}
		deadline := time.Now().Add(5 * time.Second)
		for {
			tenured := true
			for _, m := range members {
				joined, _, _, err := led.MemberFacts(m)
				if err != nil {
					t.Fatalf("MemberFacts(%s): %v", m, err)
				}
				if time.Since(joined) < invite.Threshold(
					pct, time.Since(genesis), limits.SponsorMaxWait,
				) {
					tenured = false
					break
				}
			}
			if tenured {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf(
					"the fixture's members never cleared the %g%% tenure gate",
					pct,
				)
			}
			time.Sleep(2 * time.Millisecond)
		}
	}
	isurf := &inviteSurface{
		memberTokens: memberTokens, led: led, base: "http://hall.example",
		guild: "Longhall", limits: limits, founder: founder,
		sender: sender, log: log, floorDefault: -100,
	}
	mux := http.NewServeMux()
	mountInvitationRoutes(mux, isurf)
	f := &foyer.Surface{
		Name: "Longhall", Origin: "http://hall.example",
		InviteLookup: inviteLookupOf(led),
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
		mux, nodes, led, hub.New(hub.Config{}), -100,
	)
	msurf := memberWiringOf(memberTokens, nil, led,
		founder, -100, isurf.badgesOf, 0, log)
	mountMemberRoutes(mux, msurf)
	return mux, led, keyBy
}

// generous admits everyone: the guild is seconds old, so 10% of
// its lifetime is nothing.
func generous() invite.Limits {
	return invite.Limits{
		SponsorPct: 10, CosignerPct: 10,
		SponsorMaxWait:  90 * 24 * time.Hour,
		CosignerMaxWait: 180 * 24 * time.Hour,
	}
}

// strict admits nobody but the founder: the pure 100% rule with no
// cap outruns every tenure a fresh member can hold.
func strict() invite.Limits {
	return invite.Limits{
		SponsorPct: 100, CosignerPct: 100,
		SponsorMaxWait: 0, CosignerMaxWait: 0,
	}
}

// inviteDo is one authenticated call of the invitation API.
func inviteDo(
	t *testing.T, srv *httptest.Server, key, method, path, body string,
) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	// The page assertions are the browser shape; the API routes are
	// indifferent. A machine client's invite GET now answers JSON
	// (#157), so the header decides which render the test reads.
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
