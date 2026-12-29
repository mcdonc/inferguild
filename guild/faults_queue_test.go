package main

import (
	"strings"
	"testing"
)

func TestCatalogQueueFaults(t *testing.T) {
	clearBareEnv(t)
	t.Setenv("GUILD_TOKEN", "mt_founder")
	// The proposals verb's shape.
	if code, _, errOut := execGuild(t, "catalog", "proposals",
		"stray"); code != 2 {
		t.Fatalf("proposals stray: exit %d (%s)", code, errOut)
	}
	// A broken member config refuses every queue verb.
	cfg := writeMemberConfig(t, "bogus_key: 1\n")
	for _, verb := range []string{"proposals", "list"} {
		if code, _, _ := execGuild(t, "catalog", verb,
			"--config", cfg); code != 2 {
			t.Fatalf("%s bad config: exit %d", verb, code)
		}
	}
	if code, _, _ := execGuild(t, "catalog", "approve", "a", "m",
		"--config", cfg); code != 2 {
		t.Fatalf("approve bad config: exit %d", code)
	}
	if code, _, _ := execGuild(t, "catalog", "deny", "a", "m",
		"--reason", "r", "--config", cfg); code != 2 {
		t.Fatalf("deny bad config: exit %d", code)
	}
	if code, _, _ := execGuild(t, "catalog", "delist", "m",
		"--config", cfg); code != 2 {
		t.Fatalf("delist bad config: exit %d", code)
	}
	// The member token is missing.
	t.Setenv("GUILD_TOKEN", "")
	tokCfg := writeMemberConfig(t, "tokenfile: /nonexistent.tok\n")
	for _, verb := range []string{"proposals", "list"} {
		if code, _, _ := execGuild(t, "catalog", verb,
			"--config", tokCfg); code != 2 {
			t.Fatalf("%s missing token: exit %d", verb, code)
		}
	}
	if code, _, _ := execGuild(t, "catalog", "approve", "a", "m",
		"--config", tokCfg); code != 2 {
		t.Fatalf("approve missing token: exit %d", code)
	}
	if code, _, _ := execGuild(t, "catalog", "deny", "a", "m",
		"--reason", "r", "--config", tokCfg); code != 2 {
		t.Fatalf("deny missing token: exit %d", code)
	}
	if code, _, _ := execGuild(t, "catalog", "delist", "m",
		"--config", tokCfg); code != 2 {
		t.Fatalf("delist missing token: exit %d", code)
	}
	t.Setenv("GUILD_TOKEN", "mt_founder")

	// The wire fails for every verb.
	dead := deadHall()
	if code, _, _ := execGuild(t, "catalog", "proposals",
		"--hall", dead); code != 1 {
		t.Fatalf("proposals unreachable: exit %d", code)
	}
	if code, _, _ := execGuild(t, "catalog", "approve", "a", "m",
		"--hall", dead); code != 1 {
		t.Fatalf("approve unreachable: exit %d", code)
	}
	if code, _, _ := execGuild(t, "catalog", "deny", "a", "m",
		"--reason", "r", "--hall", dead); code != 1 {
		t.Fatalf("deny unreachable: exit %d", code)
	}
	if code, _, _ := execGuild(t, "catalog", "list",
		"--hall", dead); code != 1 {
		t.Fatalf("list unreachable: exit %d", code)
	}
	if code, _, _ := execGuild(t, "catalog", "delist", "m",
		"--hall", dead); code != 1 {
		t.Fatalf("delist unreachable: exit %d", code)
	}

	// The hall refuses each verb.
	st := stubHall(t, "no", 403)
	if code, _, _ := execGuild(t, "catalog", "proposals",
		"--hall", st.URL); code != 1 {
		t.Fatalf("proposals refused: exit %d", code)
	}
	st = stubHall(t, "no", 403)
	if code, _, _ := execGuild(t, "catalog", "approve", "a", "m",
		"--hall", st.URL); code != 1 {
		t.Fatalf("approve refused: exit %d", code)
	}
	st = stubHall(t, "no", 403)
	if code, _, _ := execGuild(t, "catalog", "deny", "a", "m",
		"--reason", "r", "--hall", st.URL); code != 1 {
		t.Fatalf("deny refused: exit %d", code)
	}
	st = stubHall(t, "no", 403)
	if code, _, _ := execGuild(t, "catalog", "list",
		"--hall", st.URL); code != 1 {
		t.Fatalf("list refused: exit %d", code)
	}

	// The deny verb's shape.
	if code, _, _ := execGuild(t, "catalog", "deny",
		"a"); code != 2 {
		t.Fatalf("deny one arg: exit %d", code)
	}
	if code, _, _ := execGuild(t, "catalog", "deny", "a", "m", "x",
		"--reason", "r"); code != 2 {
		t.Fatalf("deny three args: exit %d", code)
	}
	// The list verb's shape.
	if code, _, _ := execGuild(t, "catalog", "list",
		"stray"); code != 2 {
		t.Fatalf("list stray: exit %d", code)
	}
	// A price that is not IN:OUT.
	if code, _, _ := execGuild(t, "catalog", "approve", "a", "m",
		"--price", "5"); code != 2 {
		t.Fatalf("price no colon: exit %d", code)
	}
	if code, _, _ := execGuild(t, "catalog", "approve", "a", "m",
		"--price", "x:4"); code != 2 {
		t.Fatalf("price bad in: exit %d", code)
	}
	if code, _, _ := execGuild(t, "catalog", "approve", "a", "m",
		"--price", "4:x"); code != 2 {
		t.Fatalf("price bad out: exit %d", code)
	}
}

func TestCatalogListCorruptAndEmpty(t *testing.T) {
	clearBareEnv(t)
	t.Setenv("GUILD_TOKEN", "mt_founder")
	// The /catalog answer is not JSON.
	st := stubHall(t, "not json", 200)
	if code, _, _ := execGuild(t, "catalog", "list",
		"--hall", st.URL); code != 1 {
		t.Fatalf("corrupt catalog: exit %d", code)
	}
	// The empty catalog gets its own line.
	st = stubHall(t, `{"catalog_version":1,"signature":"s",
		"catalog":{"models":[]}}`, 200)
	code, out, _ := execGuild(t, "catalog", "list", "--hall", st.URL)
	if code != 0 || !strings.Contains(out, "no models") {
		t.Fatalf("empty catalog: exit %d out %q", code, out)
	}
}
