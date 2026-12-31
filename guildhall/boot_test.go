package main

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/release"
)

type bootTestMemberStore struct{}

func (bootTestMemberStore) Issue(context.Context, string) (string, error) {
	return "", nil
}

func (bootTestMemberStore) Lookup(context.Context, string) (string, bool) {
	return "", false
}

func (bootTestMemberStore) Revoke(context.Context, string) error {
	return nil
}

func (bootTestMemberStore) RevokeMember(context.Context, string) (int, error) {
	return 0, nil
}

var testBootAddr, _ = net.ResolveTCPAddr("tcp", "127.0.0.1:8093")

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
			catalogPath:    "/var/lib/guildhall/catalog.json",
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
			"guildhall: release channel at GET /release/ (index) and /release/<file>",
			"guildhall: member API at /nodes, /tokens, /account/{address,tab} " +
				"(member token), CLI numbers at GET /account/status (node token)",
			"guildhall: invitations: sponsor 10% or 90d, cosign 50% or 180d, " +
				"member cap off, founder alice, mail off (hand-delivery)",
			"guildhall: front door at GET /, invite confirm at GET /invite/<code>, " +
				"signup at GET and POST /signup/<code> (public)",
			"guildhall: model proposals at GET /catalog/proposals (queue), " +
				"POST /catalog/proposals/approve and /deny (guild catalog ...)",
			"guildhall: founder mail: blessing notices to founder@g.example, " +
				"verdict and cosign mail to members via 127.0.0.1:25",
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

	t.Run("the surface without the catalog", func(t *testing.T) {
		cfg := serverCfg{
			ledgerPath: "/var/lib/guildhall/ledger.db",
			notify:     notifyCfg{email: "founder@g.example"},
			sweep:      sweep,
		}
		got := bootBlock("test", testBootAddr, cfg, bootTestMemberStore{},
			nil, "", false)
		joined := strings.Join(got, "\n")
		if !strings.Contains(joined,
			"founder mail: cosign mail to members via 127.0.0.1:25",
		) {
			t.Errorf("the cosign claim is missing:\n%s", joined)
		}
		if strings.Contains(joined, "blessing notices") ||
			strings.Contains(joined, "model proposals") {
			t.Errorf("the queue's claims printed without the queue:\n%s",
				joined)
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
