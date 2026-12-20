package main

// The queue CLI's parser (#119): the positional pair survives the
// verb strip in every flag order, and a malformed price refuses
// before any request.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// captureHost is the capture server's host:port the tests hand the
// CLI as --addr.
var captureHost string

// captureApprove mounts a capture server on the approve route and
// returns the map the last call posted.
func captureApprove(t *testing.T) *map[string]any {
	t.Helper()
	got := map[string]any{}
	mux := http.NewServeMux()
	mux.Handle("POST /catalog/proposals/approve",
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			dec := json.NewDecoder(r.Body)
			_ = dec.Decode(&got)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"approved": true}`))
		}),
	)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	captureHost = strings.TrimPrefix(srv.URL, "http://")
	return &got
}

// TestApproveCLIParsesPositionals pins the parse: the member and
// model are the CLI's first two positionals in every flag order —
// trailing flags, leading flags — and the posted body carries them
// with the policy fields.
func TestApproveCLIParsesPositionals(t *testing.T) {
	got := captureApprove(t)

	code := runCatalogApprove([]string{
		"alice", "qwen3-14b-q4", "--addr", captureHost,
	})
	if code != 0 {
		t.Fatalf("flags-last form exited %d — the verb strip ate the member",
			code)
	}
	if (*got)["member"] != "alice" || (*got)["model"] != "qwen3-14b-q4" {
		t.Fatalf("posted body lost the pair: %v", *got)
	}

	for k := range *got {
		delete(*got, k)
	}
	code = runCatalogApprove([]string{
		"--tier", "t2", "--price", "2:4", "alice", "qwen3-14b-q4",
		"--addr", captureHost,
	})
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
	if out, ok := (*got)["price_out"].(float64); !ok || out != 4 {
		t.Fatalf("flags-first body lost price_out: %v", *got)
	}
}

// TestApproveCLIRefuses pins the refusals: no positionals, and a
// price with trailing junk (strconv parses whole, not prefixes).
func TestApproveCLIRefuses(t *testing.T) {
	captureApprove(t)

	if code := runCatalogApprove([]string{
		"--addr", captureHost,
	}); code != 2 {
		t.Fatalf("a memberless approve exited %d, want 2", code)
	}
	if code := runCatalogApprove([]string{
		"alice", "qwen3-14b-q4", "--price", "2:4x", "--addr", captureHost,
	}); code != 2 {
		t.Fatalf("a junk price half exited %d, want 2", code)
	}
}

// TestDenyCLIRequiresReason pins the deny's own parse: the pair
// rides the same positional rule and the reason flag is required.
func TestDenyCLIRequiresReason(t *testing.T) {
	captureApprove(t)

	if code := runCatalogDeny([]string{
		"alice", "qwen3-14b-q4", "--addr", captureHost,
	}); code != 2 {
		t.Fatalf("a reasonless deny exited %d, want 2", code)
	}
}
