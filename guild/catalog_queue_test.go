package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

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

func TestApproveParsesPositionals(t *testing.T) {
	srv, got := captureHall(t, "POST /catalog/proposals/approve",
		`{"approved": true}`, http.StatusOK)
	t.Setenv("GUILD_TOKEN", "mt_founder_test")

	code, _, _ := execGuild(t, "catalog", "approve",
		"alice", "qwen3-14b-q4", "--hall", srv.URL)
	if code != 0 {
		t.Fatalf("flags-last form exited %d — the verb strip ate the member",
			code)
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
	code, _, _ = execGuild(t, "catalog", "approve", "--tier", "t2",
		"--price", "2:4", "alice", "qwen3-14b-q4",
		"--hall", srv.URL)
	if code != 0 {
		t.Fatalf("flags-first form exited %d", code)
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

func TestApproveRefuses(t *testing.T) {
	srv, _ := captureHall(t, "POST /catalog/proposals/approve",
		`{}`, http.StatusOK)

	if code, _, _ := execGuild(t, "catalog", "approve",
		"--hall", srv.URL,
	); code != 2 {
		t.Fatalf("a memberless approve exited %d, want 2", code)
	}
	t.Setenv("GUILD_TOKEN", "mt_founder_test")
	if code, _, _ := execGuild(t, "catalog", "approve",
		"alice", "qwen3-14b-q4", "--price", "2:4x", "--hall", srv.URL,
	); code != 2 {
		t.Fatalf("a junk price half exited %d, want 2", code)
	}
}

func TestDenyRequiresReason(t *testing.T) {
	srv, _ := captureHall(t, "POST /catalog/proposals/deny",
		`{}`, http.StatusOK)
	t.Setenv("GUILD_TOKEN", "mt_founder_test")

	if code, _, _ := execGuild(t, "catalog", "deny",
		"alice", "qwen3-14b-q4", "--hall", srv.URL,
	); code != 2 {
		t.Fatalf("a reasonless deny exited %d, want 2", code)
	}
}

func TestProposalsAndList(t *testing.T) {
	srv, got := captureHall(t, "GET /catalog/proposals",
		`[{"member":"daemon","model":"mock-8b-q4"}]`, http.StatusOK)
	t.Setenv("GUILD_TOKEN", "mt_founder_test")

	code, out, _ := execGuild(t, "catalog", "proposals", "--hall", srv.URL)
	if code != 0 || !strings.Contains(out, "mock-8b-q4") {
		t.Fatalf("proposals: exit %d, output %s", code, out)
	}
	if (*got)["bearer"] != "Bearer mt_founder_test" {
		t.Fatalf("proposals lost the Bearer: %v", *got)
	}

	snapshot := `{"catalog_version":2,"signature":"sig",
	  "catalog":{"models":[
	    {"id":"mock-8b-q4","quant":"q4_0","context":8192,
	     "price":{"in_per_1k":1,"out_per_1k":2},"tier_min":"t1"}]}}`
	srv2, _ := captureHall(t, "GET /catalog", snapshot, http.StatusOK)

	oldOut, buf := catalogOut, &bytes.Buffer{}
	catalogOut = buf
	code, _, _ = execGuild(t, "catalog", "list", "--hall", srv2.URL)
	catalogOut = oldOut
	if code != 0 ||
		!strings.Contains(buf.String(), "mock-8b-q4") ||
		!strings.Contains(buf.String(), "1:2") {
		t.Fatalf("list: exit %d, output %s", code, buf.String())
	}
}

func TestQueueRefusedReportsSentence(t *testing.T) {
	srv, _ := captureHall(t, "GET /catalog/proposals",
		"the founding cohort alone may act here", http.StatusForbidden)
	t.Setenv("GUILD_TOKEN", "mt_plain_test")

	code, _, errOut := execGuild(t, "catalog", "proposals", "--hall", srv.URL)
	if code != 1 || !strings.Contains(errOut, "cohort") {
		t.Fatalf("refused proposals: exit %d, stderr %s",
			code, errOut)
	}
}

func TestApproveHallBeforePair(t *testing.T) {
	srv, got := captureHall(t, "POST /catalog/proposals/approve",
		`{"approved": true}`, http.StatusOK)
	t.Setenv("GUILD_TOKEN", "mt_founder_test")
	t.Setenv("GUILD_HALL", "")

	code, out, _ := execGuild(t, "catalog", "approve", "--hall", srv.URL,
		"alice", "qwen3-14b-q4")
	if code != 0 {
		t.Fatalf("hall-first approve exited %d — output %s",
			code, out)
	}
	if (*got)["member"] != "alice" || (*got)["model"] != "qwen3-14b-q4" {
		t.Fatalf("hall-first body lost the pair: %v", *got)
	}

	srv2, got2 := captureHall(t, "POST /catalog/proposals/deny",
		`{"denied": true}`, http.StatusOK)
	code, out, _ = execGuild(t, "catalog", "deny", "--hall", srv2.URL,
		"alice", "qwen3-14b-q4", "--reason", "wrong shape")
	if code != 0 {
		t.Fatalf("hall-first deny exited %d — output %s", code, out)
	}
	if (*got2)["member"] != "alice" ||
		(*got2)["reason"] != "wrong shape" {
		t.Fatalf("hall-first deny body lost its fields: %v", *got2)
	}
}

func TestDelistVerb(t *testing.T) {
	srv, got := captureHall(t, "POST /catalog/delist",
		`{"delisted": true, "model": "qwen3-14b-q4", "catalog_version": 3}`,
		http.StatusOK)
	t.Setenv("GUILD_TOKEN", "mt_member_test")

	code, out, _ := execGuild(t, "catalog", "delist",
		"qwen3-14b-q4", "--hall", srv.URL)
	if code != 0 {
		t.Fatalf("delist exited %d — output %s", code, out)
	}
	if (*got)["model"] != "qwen3-14b-q4" {
		t.Fatalf("delist body lost the model: %v", *got)
	}
	if (*got)["bearer"] != "Bearer mt_member_test" {
		t.Fatalf("the member key did not ride the header: %v", *got)
	}
	if !strings.Contains(out, "delisted") {
		t.Fatalf("delist output lost the reply: %s", out)
	}

	// A model-less delist is a usage error, not a call.
	if code, _, _ := execGuild(t, "catalog", "delist",
		"--hall", srv.URL); code != 2 {
		t.Fatalf("a model-less delist exited %d, want 2", code)
	}
}

func TestDelistRefusedReportsSentence(t *testing.T) {
	srv, _ := captureHall(t, "POST /catalog/delist",
		"the Book of Rates holds qwen3-14b-q4, but it did not come "+
			"from your proposal — ask the founder to remove it",
		http.StatusForbidden)
	t.Setenv("GUILD_TOKEN", "mt_member_test")

	code, _, errOut := execGuild(t, "catalog", "delist",
		"qwen3-14b-q4", "--hall", srv.URL)
	if code != 1 || !strings.Contains(errOut, "did not come") {
		t.Fatalf("refused delist: exit %d, stderr %s", code, errOut)
	}
}
