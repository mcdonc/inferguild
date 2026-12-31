package release

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func TestRecipeHandlerStampsTheServedVersion(t *testing.T) {
	f := stageSet(t, nil)
	ch, err := openWith(t, f)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	srv := httptest.NewServer(ch.RecipeHandler())
	defer srv.Close()
	resp, err := http.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	ct := resp.Header.Get("Content-Type")
	if !strings.Contains(ct, "text/markdown") {
		t.Errorf("content type %q", ct)
	}
	bodyBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	body := string(bodyBytes)

	if !strings.Contains(body, "v0.1.0-3-gf0a2f63") {
		t.Errorf("the recipe never names the served version (got %.200q)",
			body)
	}
	for _, want := range []string{
		"setup probe", "guild attach", "SHA256SUMS",

		"sha256sum -c -",
		"shasum -a 256 -c -",

		"nothing needs sudo",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the recipe lacks %q", want)
		}
	}
	// The enforcement, not the substring: the recipe's fetch block
	// refuses on a failed check (exit 1 before the tar).
	if i, j := strings.Index(body, "sha256sum -c -"),
		strings.Index(body, "tar -xzf"); i >= 0 && j > i {
		if !strings.Contains(body[i:j], "exit 1") {
			t.Errorf("the recipe's check does not stop the extraction")
		}
	} else {
		t.Errorf("the recipe lost its check or its extraction")
	}
}

func TestRecipeAndJoiningTellOneStory(t *testing.T) {
	joining, err := os.ReadFile("../../JOINING.md")
	if err != nil {
		t.Fatalf("read JOINING.md: %v", err)
	}
	doc := string(joining)
	for _, want := range []string{
		"guild-recipe",
		"setup probe",
		"guild attach",
		"--quant <q>",

		"SHA256SUMS",

		"release/guild-$goos-$goarch.tar.gz",
		"nothing needs sudo",
	} {
		if !strings.Contains(doc, want) {
			t.Errorf("JOINING.md's intake lacks %q", want)
		}
	}

	order := []string{
		"setup probe",
	}
	last := -1
	for _, step := range order {
		i := strings.Index(doc, step)
		if i < 0 || i < last {
			t.Errorf("%s out of order in JOINING.md (at %d, after %d)",
				step, i, last)
		}
		last = i
	}

	// The appliance lane (#481) is one story in both texts: an
	// attach with no container and no path, with the serving box's
	// gpu stated in place of the files.
	for _, want := range []string{
		"appliance", "Olares One", "--gpu-name", "--gpu-memory-model",
		"declared rung",
	} {
		if !strings.Contains(doc, want) {
			t.Errorf("JOINING.md's intake lacks %q", want)
		}
		if !strings.Contains(RecipeText, want) {
			t.Errorf("the recipe lacks %q", want)
		}
	}

	if i := strings.LastIndex(doc, "guild attach --engine-url"); i < last {
		t.Errorf("attach at %d, after check at %d — the intake ends with attach",
			i, last)
	}
	// The enforcement, not the substring: JOINING's fetch block
	// gates everything on the check — the tar AND the attach sit
	// inside the then-branch, the failure message in the else
	// (round 4's ungated subshell; round 5's ungated attach).
	then := strings.Index(doc, "; then\n")
	if then < 0 {
		t.Fatalf("JOINING's fetch block lost its if shape")
	}
	rest := doc[then:]
	els := strings.Index(rest, "\nelse")
	if els < 0 {
		t.Fatalf("JOINING's fetch block lost its else")
	}
	branch := rest[:els]
	for _, want := range []string{"tar -xzf", "./guild attach"} {
		if !strings.Contains(branch, want) {
			t.Errorf("JOINING's %q sits outside the then-branch",
				want)
		}
	}
	if !strings.Contains(doc, "checksum failed") {
		t.Errorf("JOINING's fetch block lost its failure message")
	}

	for _, gone := range []string{
		"guild.sh", "awaiting_member", "guild link", "claim id",
		// The hash lane's vocabulary is gone (#539): the merged
		// lane drafts from declared facts, and neither text may
		// teach the deleted verbs or flags again.
		"setup locate", "setup check", "--container", "--path",
		"four facts", "hash lane",
	} {
		if strings.Contains(doc, gone) {
			t.Errorf("JOINING.md still carries %q (retired, #242)",
				gone)
		}
		if strings.Contains(RecipeText, gone) {
			t.Errorf("the recipe still carries %q (retired, #242)",
				gone)
		}
	}
}
