package main

// The setup verbs' tests (#148): schema (the contract), check
// (detection and the HF layout), locate (the usual roots), and
// probe (the engine's OpenAI surface). write and the accepted
// catalog file have their own file — setup_write_test.go.

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// ggufDir makes a directory holding one gguf file and returns the
// dir and the file's byte count — the smallest set every verb can
// detect.
func ggufDir(t *testing.T, name string) (string, int64) {
	t.Helper()
	dir := t.TempDir()
	b := []byte("weights for " + name)
	if err := os.WriteFile(
		filepath.Join(dir, name+".gguf"), b, 0o644,
	); err != nil {
		t.Fatal(err)
	}
	return dir, int64(len(b))
}

// captureStdout runs fn with os.Stdout swapped for a pipe and
// returns everything the verb printed — the JSON contract's read
// side. Reads to EOF: a large locate answer must not truncate on a
// buffer-sized read.
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	defer func() { os.Stdout = old }()
	done := make(chan string, 1)
	go func() {
		b, _ := io.ReadAll(r)
		done <- string(b)
	}()
	fn()
	w.Close()
	out := <-done
	r.Close()
	return out
}

// decodeInto parses one line of JSON into v.
func decodeInto(t *testing.T, out string, v any) {
	t.Helper()
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), v); err != nil {
		t.Fatalf("the verb's answer is not JSON (%v): %q", err, out)
	}
}

// ---------------------------------------------------------------- schema

func TestSetupSchemaIsAConfigTheDaemonBoots(t *testing.T) {
	// The schema example is the contract an agent writes against;
	// it must be a config loadEngineConfig accepts as written.
	path := filepath.Join(t.TempDir(), "engine.json")
	if err := os.WriteFile(
		path, []byte(setupSchemaExample), 0o644,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := loadEngineConfig(path, ""); err != nil {
		t.Fatalf("the schema example is not a bootable config: %v", err)
	}
}

func TestSetupSchemaNamesEveryField(t *testing.T) {
	out := captureStdout(t, func() {
		if code := runSetupSchema(nil); code != 0 {
			t.Fatalf("schema exit %d", code)
		}
	})
	// Every field of engineFile and ModelSpec, by json tag: an
	// agent must never guess a field name.
	fields := []string{
		"identity", "url", "parallel", "models",
		"probe_interval_s", "probe_collapse", "probe_floor_ms",
		"probe_recover_count", "pause_drain_s",
		"id", "container", "path", "quant", "context",
	}
	for _, f := range fields {
		if !strings.Contains(out, `"`+f+`"`) {
			t.Errorf("the schema example never names %q", f)
		}
	}
	if !strings.Contains(out, "notes") {
		t.Error("the schema example carries no notes block")
	}
}

// ---------------------------------------------------------------- check

func TestSetupCheckGGUF(t *testing.T) {
	dir, want := ggufDir(t, "mock-8b-q4")
	res, err := checkSet("gguf", dir)
	if err != nil {
		t.Fatalf("checkSet: %v", err)
	}
	if res.Container != "gguf" || res.Total != want {
		t.Fatalf("got %+v, want total %d", res, want)
	}
	if len(res.Files) != 1 || res.Files[0].Name != "mock-8b-q4.gguf" {
		t.Fatalf("files: %+v", res.Files)
	}
}

func TestSetupCheckRefusesAmbiguity(t *testing.T) {
	dir := t.TempDir()
	for _, n := range []string{"a.gguf", "b.gguf"} {
		if err := os.WriteFile(
			filepath.Join(dir, n), []byte(n), 0o644,
		); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := checkSet("gguf", dir); err == nil {
		t.Fatal("two gguf files checked clean — the lane refuses, so must check")
	}
}

func TestSetupCheckRefusesEmptyDir(t *testing.T) {
	dir := t.TempDir()
	_, err := checkSet("safetensors", dir)
	if err == nil {
		t.Fatal("an empty directory checked clean")
	}
	if !strings.Contains(err.Error(), "safetensors") {
		t.Fatalf("the refusal does not name the container: %v", err)
	}
}

func TestSetupCheckResolvesHFSnapshot(t *testing.T) {
	// The hub layout: a models--org--model top directory whose set
	// files live under snapshots/<rev>/. The top directory carries
	// no set itself, so check resolves to the snapshot and reports
	// that one.
	top := t.TempDir()
	snap := filepath.Join(top, "snapshots", "abc123")
	if err := os.MkdirAll(snap, 0o755); err != nil {
		t.Fatal(err)
	}
	b := []byte("snapshot weights")
	if err := os.WriteFile(
		filepath.Join(snap, "model.gguf"), b, 0o644,
	); err != nil {
		t.Fatal(err)
	}
	res, err := checkSet("gguf", top)
	if err != nil {
		t.Fatalf("checkSet through the HF layout: %v", err)
	}
	if res.Path != snap {
		t.Fatalf("resolved to %q, want %q", res.Path, snap)
	}
	if res.ResolvedFrom != top {
		t.Fatalf("resolved_from %q, want %q", res.ResolvedFrom, top)
	}
	if res.Total != int64(len(b)) {
		t.Fatalf("total %d, want %d", res.Total, len(b))
	}
}

func TestSetupCheckRefusesAmbiguousSnapshots(t *testing.T) {
	top := t.TempDir()
	for _, rev := range []string{"aaa", "bbb"} {
		snap := filepath.Join(top, "snapshots", rev)
		if err := os.MkdirAll(snap, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(
			filepath.Join(snap, "model.gguf"), []byte(rev), 0o644,
		); err != nil {
			t.Fatal(err)
		}
	}
	_, err := checkSet("gguf", top)
	if err == nil {
		t.Fatal("two snapshots with sets resolved cleanly")
	}
	if !strings.Contains(err.Error(), "not guessable") {
		t.Fatalf("the refusal does not name the ambiguity: %v", err)
	}
}

func TestSetupCheckCLIShape(t *testing.T) {
	dir, _ := ggufDir(t, "m")
	out := captureStdout(t, func() {
		code := runSetupCheck([]string{
			"--container", "gguf", "--path", dir,
		})
		if code != 0 {
			t.Fatalf("exit %d", code)
		}
	})
	var res setupCheckResult
	decodeInto(t, out, &res)
	if res.Container != "gguf" || len(res.Files) != 1 {
		t.Fatalf("answer: %+v", res)
	}
	// The refusal shape: one JSON object with the error, exit 1.
	out = captureStdout(t, func() {
		code := runSetupCheck([]string{"--container", "gguf"})
		if code != 2 {
			t.Fatalf("missing --path exited %d, want 2", code)
		}
	})
	if strings.TrimSpace(out) != "" {
		t.Errorf("a usage refusal printed stdout %q", out)
	}
}

// ---------------------------------------------------------------- locate

func TestSetupLocateFindsHFHubWeights(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("HF_HOME", filepath.Join(home, ".cache", "huggingface"))
	id := "qwenmock-14b"
	snap := filepath.Join(
		home, ".cache", "huggingface", "hub",
		"models--mock--"+id, "snapshots", "rev1",
	)
	if err := os.MkdirAll(snap, 0o755); err != nil {
		t.Fatal(err)
	}
	b := []byte("hf weights")
	if err := os.WriteFile(
		filepath.Join(snap, id+".gguf"), b, 0o644,
	); err != nil {
		t.Fatal(err)
	}
	out := captureStdout(t, func() {
		code := runSetupLocate([]string{"--id", id})
		if code != 0 {
			t.Fatalf("exit %d", code)
		}
	})
	var res setupLocateResult
	decodeInto(t, out, &res)
	if len(res.Candidates) != 1 {
		t.Fatalf("candidates: %+v", res.Candidates)
	}
	c := res.Candidates[0]
	if c.Path != snap {
		t.Fatalf("candidate %q, want %q", c.Path, snap)
	}
	if len(c.Containers) == 0 || c.Containers[0] != "gguf" {
		t.Fatalf("containers: %v", c.Containers)
	}
	if c.Bytes != int64(len(b)) {
		t.Fatalf("bytes %d, want %d", c.Bytes, len(b))
	}
}

func TestSetupLocatePathModeSkipsTheWalk(t *testing.T) {
	dir, want := ggufDir(t, "somewhere-model")
	out := captureStdout(t, func() {
		code := runSetupLocate([]string{"--id", "x", "--path", dir})
		if code != 0 {
			t.Fatalf("exit %d", code)
		}
	})
	var res setupLocateResult
	decodeInto(t, out, &res)
	if len(res.Candidates) != 1 || res.Candidates[0].Bytes != want {
		t.Fatalf("candidates: %+v", res.Candidates)
	}
}

func TestSetupLocateNoMatchIsExitOne(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("HF_HOME", filepath.Join(home, "hf"))
	out := captureStdout(t, func() {
		code := runSetupLocate([]string{"--id", "no-such-model-xyz"})
		if code != 1 {
			t.Fatalf("exit %d, want 1", code)
		}
	})
	var res setupLocateResult
	decodeInto(t, out, &res)
	if len(res.Candidates) != 0 {
		t.Fatalf("candidates: %+v", res.Candidates)
	}
}

func TestIDMatchesIgnoresPunctuation(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(
		filepath.Join(dir, "Qwen4-35B-Q4_K_M.gguf"), []byte("x"), 0o644,
	); err != nil {
		t.Fatal(err)
	}
	if !idMatches(dir, "qwen4-35b") {
		t.Error("the id's punctuation-free form did not match the file")
	}
	if idMatches(dir, "gpt-4") {
		t.Error("an unrelated id matched")
	}
	if idMatches(dir, "") {
		t.Error("the empty id matched")
	}
}

// ---------------------------------------------------------------- probe

func TestSetupProbeReadsModelsAndHint(t *testing.T) {
	handler := http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1/models":
				_, _ = w.Write([]byte(
					`{"data":[{"id":"qwenmock-14b"}]}`))
			case "/props":
				_, _ = w.Write([]byte(
					`{"model_path":"/models/qwenmock.gguf"}`))
			}
		})
	srv := httptest.NewServer(handler)
	defer srv.Close()
	out := captureStdout(t, func() {
		code := runSetupProbe([]string{"--engine-url", srv.URL})
		if code != 0 {
			t.Fatalf("exit %d", code)
		}
	})
	var res setupProbeResult
	decodeInto(t, out, &res)
	if len(res.Models) != 1 || res.Models[0].ID != "qwenmock-14b" {
		t.Fatalf("models: %+v", res.Models)
	}
	if res.Models[0].PathHint != "/models/qwenmock.gguf" {
		t.Fatalf("hint: %+v", res.Models[0])
	}
}

func TestSetupProbePathLikeIDCarriesItsOwnHint(t *testing.T) {
	handler := http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(
				`{"data":[{"id":"/models/only.gguf"}]}`))
		})
	srv := httptest.NewServer(handler)
	defer srv.Close()
	out := captureStdout(t, func() {
		code := runSetupProbe([]string{"--engine-url", srv.URL})
		if code != 0 {
			t.Fatalf("exit %d", code)
		}
	})
	var res setupProbeResult
	decodeInto(t, out, &res)
	if res.Models[0].PathHint != "/models/only.gguf" {
		t.Fatalf("hint: %+v", res.Models[0])
	}
}

func TestSetupProbeMultiModelNeverBorrowsOneHint(t *testing.T) {
	// /props names one loaded model's path; a fleet's ids must not
	// each carry it. The hint only ever applies to a single served
	// id, and /props is not consulted at all otherwise.
	handler := http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1/models":
				_, _ = w.Write([]byte(
					`{"data":[{"id":"a"},{"id":"b"}]}`))
			case "/props":
				_, _ = w.Write([]byte(
					`{"model_path":"/models/a.gguf"}`))
			}
		})
	srv := httptest.NewServer(handler)
	defer srv.Close()
	out := captureStdout(t, func() {
		code := runSetupProbe([]string{"--engine-url", srv.URL})
		if code != 0 {
			t.Fatalf("exit %d", code)
		}
	})
	var res setupProbeResult
	decodeInto(t, out, &res)
	for _, m := range res.Models {
		if m.PathHint != "" {
			t.Errorf("model %s carries a borrowed hint %q",
				m.ID, m.PathHint)
		}
	}
}

func TestSetupProbeDownEngineIsExitOne(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {}))
	url := srv.URL
	srv.Close() // nothing listens now
	out := captureStdout(t, func() {
		code := runSetupProbe([]string{"--engine-url", url})
		if code != 1 {
			t.Fatalf("exit %d, want 1", code)
		}
	})
	var res struct {
		Error string `json:"error"`
	}
	decodeInto(t, out, &res)
	if res.Error == "" {
		t.Fatal("the refusal carried no error")
	}
}
