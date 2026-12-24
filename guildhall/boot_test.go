package main

import (
	"net"
	"strings"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/release"
)

// bootTestMemberStore is the minimal non-nil membertoken.Store: the
// boot block only ever checks that the store is present, never calls
// through it, so the methods are unreachable stubs.
type bootTestMemberStore struct{}

func (bootTestMemberStore) Issue(string) (string, error) { return "", nil }
func (bootTestMemberStore) Lookup(string) (string, bool) { return "", false }
func (bootTestMemberStore) Revoke(string) error          { return nil }
func (bootTestMemberStore) RevokeMember(string) (int, error) {
	return 0, nil
}

// testBootAddr is the listener's address in the boot block: a TCP
// address renders as "127.0.0.1:8093", the shape the lane scripts
// see.
var testBootAddr, _ = net.ResolveTCPAddr("tcp", "127.0.0.1:8093")

// TestBootBlock pins the shape the daemon prints at boot (#313): the
// listening line first, then one "guildhall:" line per mounted
// surface, in order, and silence for every surface that is not
// mounted. The lane scripts grep these lines, so the exact strings
// and the absence of the unmounted ones are the contract.
func TestBootBlock(t *testing.T) {
	sweep := sweepCfg{interval: 24 * time.Hour, sliceBP: 100, keepBack: 0}

	t.Run("dev loop claims only what mounts", func(t *testing.T) {
		cfg := serverCfg{sweep: sweep}
		got := bootBlock("test", testBootAddr, cfg, nil, nil, "", false)
		want := []string{
			"guildhall test listening on 127.0.0.1:8093: /node (ws), " +
				"/v1/chat/completions and /v1/models (http) " +
				"(auth: off (--auth=false, dev loop))",
			"guildhall: CLI numbers at GET /account/status (node token)",
			"guildhall: front door at GET / (public)",
			"guildhall: sweep every 24h0m0s: 100bp of the surplus above 0 kept back",
		}
		if len(got) != len(want) {
			t.Fatalf("dev-loop block = %d lines, want %d: %q",
				len(got), len(want), got)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Errorf("line %d =\n%q\nwant\n%q", i, got[i], want[i])
			}
		}
		// The unmounted surfaces claim nothing: no release channel,
		// member API, invitations, invite/signup pages, proposals,
		// founder mail, or absence doorbell. The front door always
		// mounts, so it is above, not absent.
		joined := strings.Join(got, "\n")
		for _, absent := range []string{
			"release channel", "member API", "invitations:", "invite confirm",
			"signup at", "model proposals", "founder mail",
			"absence doorbell", "node-token seed",
		} {
			if strings.Contains(joined, absent) {
				t.Errorf("dev-loop block claims the unmounted %q: %q",
					absent, joined)
			}
		}
	})

	t.Run("every mounted surface gets its own line", func(t *testing.T) {
		cfg := serverCfg{
			ledgerPath:     "/var/lib/guildhall/ledger.db",
			nodeTokensPath: "/var/lib/guildhall/tokens.json",
			inv: inviteCfg{sponsorPct: 10, cosignerPct: 50,
				sponsorWait:  90 * 24 * time.Hour,
				cosignerWait: 180 * 24 * time.Hour,
				founder:      "alice"},
			notify: notifyCfg{email: "founder@g.example"},
			absence: absenceCfg{ownerAfter: 168 * time.Hour,
				modelAfter: 72 * time.Hour},
			sweep: sweep,
		}
		got := bootBlock("test", testBootAddr, cfg, bootTestMemberStore{},
			&release.Channel{}, "", true)
		want := []string{
			"guildhall test listening on 127.0.0.1:8093: /node (ws), " +
				"/v1/chat/completions and /v1/models (http) " +
				"(node-token seed: /var/lib/guildhall/tokens.json) " +
				"(auth: credential stores: ledger /var/lib/guildhall/ledger.db)",
			"guildhall: release channel at GET /release/<file>",
			"guildhall: member API at /nodes, /tokens, /account/{address,tab} " +
				"(member token), CLI numbers at GET /account/status (node token)",
			"guildhall: invitations: sponsor 10% or 90d, cosign 50% or 180d, " +
				"member cap off, founder alice, mail off (hand-delivery)",
			"guildhall: front door at GET /, invite confirm at GET /invite/<code>, " +
				"signup at GET and POST /signup/<code> (public)",
			"guildhall: model proposals at GET /catalog/proposals (queue), " +
				"POST /catalog/proposals/approve and /deny (guild catalog ...)",
			"guildhall: founder mail: blessing notices to founder@g.example, " +
				"verdict mail to members via 127.0.0.1:25",
			"guildhall: absence doorbell: owner mail after 168h0m0s, " +
				"founder model mail after 72h0m0s",
			"guildhall: sweep every 24h0m0s: 100bp of the surplus above 0 kept back",
		}
		if len(got) != len(want) {
			t.Fatalf("mounted block = %d lines, want %d:\n%s",
				len(got), len(want), strings.Join(got, "\n"))
		}
		for i := range want {
			if got[i] != want[i] {
				t.Errorf("line %d =\n%q\nwant\n%q", i, got[i], want[i])
			}
		}
	})

	t.Run("TLS flips the scheme and the websocket", func(t *testing.T) {
		cfg := serverCfg{tlsCert: "/cert.pem", sweep: sweep}
		got := bootBlock("test", testBootAddr, cfg, nil, nil, "", false)
		if !strings.Contains(got[0], "/node (wss)") ||
			!strings.Contains(got[0], "/v1/models (https)") {
			t.Errorf("TLS listening line lacks wss/https: %q", got[0])
		}
	})
}
