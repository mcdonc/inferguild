package main

// The founder catalog verbs' client tests (#191, ported from the
// guildhall queue CLI's): the positional pair survives the verb
// strip in every flag order, the posted body carries the policy
// fields, the Bearer is the founder key, and the refusals exit
// before any request. The hall-side halves — the gate, the merge,
// the queue — are pinned in the guildhall package.

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// captureHall boots a capture server answering the queue routes and
// returns its base URL plus the map the last call posted. The
// Bearer the call sent lands in got["bearer"].
func captureHall(
	t *testing.T, path, reply string, status int,
) (*httptest.Server, *map[string]any) {
	t.Helper()
	got := map[string]any{}
	mux := http.NewServeMux()
	mux.Handle(path,
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Body != nil {
				dec := json.NewDecoder(r.Body)
				_ = dec.Decode(&got)
			}
			got["bearer"] = r.Header.Get("Authorization")
			got["method"] = r.Method
			w.WriteHeader(status)
			_, _ = w.Write([]byte(reply))
		}),
	)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, &got
}

// TestApproveParsesPositionals pins the parse: the member and model
// are the verb's first two positionals in every flag order —
// trailing flags, leading flags — and the posted body carries them
// with the policy fields and the founder's Bearer.
func TestApproveParsesPositionals(t *testing.T) {
	srv, got := captureHall(t, "POST /catalog/proposals/approve",
		`{"approved": true}`, http.StatusOK)
	t.Setenv("GUILD_TOKEN", "mt_founder_test")

	out := captureVerb(t, func() int {
		return runCatalogApprove(discardLog(), []string{
			"alice", "qwen3-14b-q4", "--hall", srv.URL,
		})
	})
	if out.code != 0 {
		t.Fatalf("flags-last form exited %d — the verb strip ate the member",
			out.code)
	}
	if (*got)["member"] != "alice" || (*got)["model"] != "qwen3-14b-q4" {
		t.Fatalf("posted body lost the pair: %v", *got)
	}
	if (*got)["bearer"] != "Bearer mt_founder_test" {
		t.Fatalf("the founder key did not ride the header: %v", *got)
	}

	for k := range *got {
		delete(*got, k)
	}
	out = captureVerb(t, func() int {
		return runCatalogApprove(discardLog(), []string{
			"--tier", "t2", "--price", "2:4", "alice", "qwen3-14b-q4",
			"--hall", srv.URL,
		})
	})
	if out.code != 0 {
		t.Fatalf("flags-first form exited %d", out.code)
	}
	if (*got)["member"] != "alice" || (*got)["model"] != "qwen3-14b-q4" {
		t.Fatalf("flags-first body lost the pair: %v", *got)
	}
	if (*got)["tier"] != "t2" {
		t.Fatalf("flags-first body lost the tier: %v", *got)
	}
	if in, ok := (*got)["price_in"].(float64); !ok || in != 2 {
		t.Fatalf("flags-first body lost price_in: %v", *got)
	}
	if out2, ok := (*got)["price_out"].(float64); !ok || out2 != 4 {
		t.Fatalf("flags-first body lost price_out: %v", *got)
	}
}

// TestApproveRefuses pins the refusals: no positionals, a price
// with trailing junk (strconv parses whole, not prefixes), and no
// key anywhere — all exit 2 before any request.
func TestApproveRefuses(t *testing.T) {
	srv, _ := captureHall(t, "POST /catalog/proposals/approve",
		`{}`, http.StatusOK)

	if code := runCatalogApprove(discardLog(), []string{
		"--hall", srv.URL,
	}); code != 2 {
		t.Fatalf("a memberless approve exited %d, want 2", code)
	}
	t.Setenv("GUILD_TOKEN", "mt_founder_test")
	if code := runCatalogApprove(discardLog(), []string{
		"alice", "qwen3-14b-q4", "--price", "2:4x", "--hall", srv.URL,
	}); code != 2 {
		t.Fatalf("a junk price half exited %d, want 2", code)
	}
}

// TestDenyRequiresReason pins the deny's own parse: the pair rides
// the same positional rule and the reason flag is required.
func TestDenyRequiresReason(t *testing.T) {
	srv, _ := captureHall(t, "POST /catalog/proposals/deny",
		`{}`, http.StatusOK)
	t.Setenv("GUILD_TOKEN", "mt_founder_test")

	if code := runCatalogDeny(discardLog(), []string{
		"alice", "qwen3-14b-q4", "--hall", srv.URL,
	}); code != 2 {
		t.Fatalf("a reasonless deny exited %d, want 2", code)
	}
}

// TestProposalsAndList pins the reads: proposals prints the hall's
// queue JSON, and list renders the accepted snapshot's table from
// the same catalogview the offline verb uses.
func TestProposalsAndList(t *testing.T) {
	srv, got := captureHall(t, "GET /catalog/proposals",
		`[{"member":"daemon","model":"mock-8b-q4"}]`, http.StatusOK)
	t.Setenv("GUILD_TOKEN", "mt_founder_test")

	out := captureVerb(t, func() int {
		return runCatalogProposals(discardLog(), []string{"--hall", srv.URL})
	})
	if out.code != 0 || !strings.Contains(out.exit, "mock-8b-q4") {
		t.Fatalf("proposals: exit %d, output %s", out.code, out.exit)
	}
	if (*got)["bearer"] != "Bearer mt_founder_test" {
		t.Fatalf("proposals lost the Bearer: %v", *got)
	}

	snapshot := `{"catalog_version":2,"signature":"sig",
	  "catalog":{"models":[
	    {"id":"mock-8b-q4","quant":"q4_0","context":8192,
	     "price":{"in_per_1k":1,"out_per_1k":2},"tier_min":"t1"}]}}`
	srv2, _ := captureHall(t, "GET /catalog", snapshot, http.StatusOK)
	// The table renders through catalogOut (catalogview's writer
	// var); point it at a buffer for the capture.
	oldOut, buf := catalogOut, &bytes.Buffer{}
	catalogOut = buf
	code := runCatalogList(discardLog(), []string{"--hall", srv2.URL})
	catalogOut = oldOut
	if code != 0 ||
		!strings.Contains(buf.String(), "mock-8b-q4") ||
		!strings.Contains(buf.String(), "1:2") {
		t.Fatalf("list: exit %d, output %s", code, buf.String())
	}
}

// TestQueueRefusedReportsSentence pins the refusal path: a 403 from
// the gate (a plain member's key) exits 1 with the hall's sentence.
func TestQueueRefusedReportsSentence(t *testing.T) {
	srv, _ := captureHall(t, "GET /catalog/proposals",
		"the founding cohort alone may act here", http.StatusForbidden)
	t.Setenv("GUILD_TOKEN", "mt_plain_test")

	out := captureVerbErr(t, func() int {
		return runCatalogProposals(captureLog(), []string{"--hall", srv.URL})
	})
	if out.code != 1 || !strings.Contains(out.err, "cohort") {
		t.Fatalf("refused proposals: exit %d, stderr %s",
			out.code, out.err)
	}
}

// TestApproveHallBeforePair pins the flag-order fix: a --hall that
// parses in the first pass (before the positional pair) must
// survive the second pass — the founder names the hall, whichever
// side of the pair the flag lands on. The pair-after-flags form
// once fell to the dev default and blessed the wrong hall.
func TestApproveHallBeforePair(t *testing.T) {
	srv, got := captureHall(t, "POST /catalog/proposals/approve",
		`{"approved": true}`, http.StatusOK)
	t.Setenv("GUILD_TOKEN", "mt_founder_test")
	t.Setenv("GUILD_HALL", "")

	out := captureVerb(t, func() int {
		return runCatalogApprove(discardLog(), []string{
			"--hall", srv.URL, "alice", "qwen3-14b-q4",
		})
	})
	if out.code != 0 {
		t.Fatalf("hall-first approve exited %d — output %s",
			out.code, out.exit)
	}
	if (*got)["member"] != "alice" || (*got)["model"] != "qwen3-14b-q4" {
		t.Fatalf("hall-first body lost the pair: %v", *got)
	}

	srv2, got2 := captureHall(t, "POST /catalog/proposals/deny",
		`{"denied": true}`, http.StatusOK)
	out = captureVerb(t, func() int {
		return runCatalogDeny(discardLog(), []string{
			"--hall", srv2.URL, "alice", "qwen3-14b-q4",
			"--reason", "wrong shape",
		})
	})
	if out.code != 0 {
		t.Fatalf("hall-first deny exited %d — output %s", out.code, out.exit)
	}
	if (*got2)["member"] != "alice" ||
		(*got2)["reason"] != "wrong shape" {
		t.Fatalf("hall-first deny body lost its fields: %v", *got2)
	}
}
