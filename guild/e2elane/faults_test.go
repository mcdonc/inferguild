package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/guild/internal/engine"
	"github.com/mcdonc/inferguild/guild/internal/gpu"
)

// The lane's own tests. The selftest mode is the negative control
// and runs in-process; the real lane's happy path runs against the
// test binary re-launched as a fake llama-server (stubBin), which
// serves the engine's shape correctly so the supervisors reach
// active and the checks run to their verdicts.

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "-e2elane-stub" {
		serveStubChild()
		return
	}
	os.Exit(m.Run())
}

// repoRoot finds the repository root from this file's location —
// the selftest and the real lane read the checked-in goldens by a
// path relative to it.
func repoRoot(t *testing.T) string {
	t.Helper()
	_, this, _, ok := runtime.Caller(1)
	if !ok {
		t.Fatal("no caller location")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(this), "..", ".."))
}

func discardLaneLog() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// ---------------------------------------------------------------- the
// stub child

// serveStubChild is the stub-bin re-exec: the test binary relaunched
// as the lane's llama-server. It serves the good engine's shape on
// the --port the lane picked and blocks until the lane kills it.
func serveStubChild() {
	port := ""
	for i, a := range os.Args {
		if a == "--port" && i+1 < len(os.Args) {
			port = os.Args[i+1]
		}
	}
	if port == "" {
		fmt.Fprintln(os.Stderr, "e2elane-stub: no --port")
		os.Exit(2)
	}
	l, err := net.Listen("tcp", "127.0.0.1:"+port)
	if err != nil {
		fmt.Fprintln(os.Stderr, "e2elane-stub:", err)
		os.Exit(2)
	}
	srv := &http.Server{
		Handler:           goodStubMux(),
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() { _ = srv.Serve(l) }()
	select {} // block until the lane kills the child
}

// goodStubMux is the engine's shape served correctly: green health,
// honest slots, a template answer, and a completion that reports the
// usage and timings the benchmark and the prefill check read.
func goodStubMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"status":"ok"}`)
	})
	mux.HandleFunc("/slots", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w,
			`[{"id":0,"n_ctx":2048,"is_processing":false},`+
				`{"id":1,"n_ctx":2048,"is_processing":false}]`)
	})
	mux.HandleFunc("/apply-template",
		func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"prompt":"stub template"}`)
		})
	mux.HandleFunc("/v1/chat/completions",
		func(w http.ResponseWriter, req *http.Request) {
			if strings.Contains(requestBody(req), `"stream":true`) {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w,
					"data: {\"choices\":[{\"delta\":{\"role\":\"assistant\"}}]}\n\n"+
						"data: {\"choices\":[{\"delta\":{\"content\":\"OK\"}}]}\n\n"+
						"data: [DONE]\n\n")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w,
				`{"choices":[{"message":{"content":"OK","reasoning_content":""},`+
					`"finish_reason":"stop"}],`+
					`"usage":{"prompt_tokens":10,"completion_tokens":50},`+
					`"timings":{"prompt_n":10,"prompt_ms":100,`+
					`"prompt_per_second":1000,"predicted_n":50,`+
					`"predicted_ms":100,"predicted_per_second":500}}`)
		})
	return mux
}

// stubBin writes the wrapper the lane spawns as its llama-server:
// the test binary relaunched in stub mode.
func stubBin(t *testing.T) string {
	t.Helper()
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(t.TempDir(), "fake-llama-server")
	body := "#!/bin/sh\nexec " + shQuote(bin) + " -e2elane-stub \"$@\"\n"
	if err := os.WriteFile(script, []byte(body), 0755); err != nil {
		t.Fatal(err)
	}
	return script
}

func shQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// ---------------------------------------------------------------- the
// real lane

// TestRunRealWithStubEngine runs the real lane against the stub-bin
// engine: both supervisors reach active, every check runs, the
// template and completion drift from the goldens, and the lane
// reports the drift and fails — the full path except a real engine.
func TestRunRealWithStubEngine(t *testing.T) {
	root := repoRoot(t)
	out := t.TempDir()
	model := filepath.Join(t.TempDir(), "smoke.gguf")
	if err := os.WriteFile(model, []byte("stub weights"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := &laneConfig{
		llamaBin:  stubBin(t),
		model:     model,
		modelID:   pinnedModelID,
		goldenDir: filepath.Join(root, defaultGolden),
		outDir:    out,
		identity:  "stub-engine",
		threads:   defaultThreads,
		parallel:  defaultParallel,
		ctx:       defaultCtx,
	}
	err := runReal(cfg, discardLaneLog())
	if err == nil || !strings.Contains(err.Error(), "checks failed") {
		t.Fatalf("runReal: %v", err)
	}
	b, readErr := os.ReadFile(filepath.Join(out, "lane-report.json"))
	if readErr != nil {
		t.Fatal(readErr)
	}
	if !strings.Contains(string(b), `"ok": true`) ||
		!strings.Contains(string(b), `"ok": false`) {
		t.Errorf("report = %s, want a mix of passes and failures", b)
	}
}

// TestRunRealRefusals walks the real lane's door: no engine, no
// model, missing goldens, and an out dir under a read-only parent.
func TestRunRealRefusals(t *testing.T) {
	log := discardLaneLog()
	if err := runReal(&laneConfig{}, log); err == nil ||
		!strings.Contains(err.Error(), "real mode needs") {
		t.Errorf("no flags: %v", err)
	}
	if err := runReal(&laneConfig{
		llamaBin: "/nonexistent-llama-server",
		model:    "/nonexistent-model.gguf",
	}, log); err == nil ||
		!strings.Contains(err.Error(), "nonexistent") {
		t.Errorf("missing paths: %v", err)
	}

	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	model := filepath.Join(dir, "model.gguf")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(model, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := runReal(&laneConfig{
		llamaBin:  bin,
		model:     model,
		goldenDir: filepath.Join(dir, "no-goldens"),
		outDir:    filepath.Join(dir, "out"),
	}, log); err == nil || !strings.Contains(err.Error(), "golden") {
		t.Errorf("missing goldens: %v", err)
	}

	// An out dir under a read-only parent: the mkdir fails.
	if os.Geteuid() != 0 {
		goldDir := filepath.Join(dir, "goldens")
		if err := os.MkdirAll(goldDir, 0755); err != nil {
			t.Fatal(err)
		}
		for name, body := range map[string]string{
			"template.txt":   "t",
			"completion.txt": "c",
		} {
			if err := os.WriteFile(
				filepath.Join(goldDir, name), []byte(body), 0600,
			); err != nil {
				t.Fatal(err)
			}
		}
		ro := filepath.Join(dir, "ro")
		if err := os.MkdirAll(ro, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(ro, 0500); err != nil {
			t.Fatal(err)
		}
		out := filepath.Join(ro, "out")
		err := runReal(&laneConfig{
			llamaBin:  bin,
			model:     model,
			goldenDir: goldDir,
			outDir:    out,
		}, log)
		_ = os.Chmod(ro, 0700)
		if err == nil || !strings.Contains(err.Error(), ro) {
			t.Errorf("read-only out: %v", err)
		}
	}
}

// TestRunDispatch drives run() itself: the flag set, the parse, and
// both dispatch arms.
func TestRunDispatch(t *testing.T) {
	root := repoRoot(t)
	t.Chdir(root) // the selftest reads the checked-in goldens by path
	oldArgs := os.Args
	oldCmd := flag.CommandLine
	t.Cleanup(func() {
		os.Args = oldArgs
		flag.CommandLine = oldCmd
	})

	// No flags: the dispatch lands on the real lane, which refuses.
	os.Args = []string{"e2elane"}
	flag.CommandLine = flag.NewFlagSet("e2elane", flag.ContinueOnError)
	if err := run(discardLaneLog()); err == nil ||
		!strings.Contains(err.Error(), "real mode needs") {
		t.Errorf("no flags: %v", err)
	}

	// The selftest arm: the whole negative control, in-process.
	os.Args = []string{"e2elane", "-selftest"}
	flag.CommandLine = flag.NewFlagSet("e2elane", flag.ContinueOnError)
	if err := run(discardLaneLog()); err != nil {
		t.Errorf("selftest: %v", err)
	}
}

// ---------------------------------------------------------------- mint

// TestMintGuildFaults: a model that does not exist fails the digest,
// and a temp dir that cannot be made fails the mint's own dir.
func TestMintGuildFaults(t *testing.T) {
	if _, err := mintGuild("id", "m", "/nonexistent-model.gguf"); err == nil {
		t.Error("missing model minted")
	}
	dir := t.TempDir()
	model := filepath.Join(dir, "m.gguf")
	if err := os.WriteFile(model, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", "/nonexistent-tmpdir-xyz")
	if _, err := mintGuild("id", "m", model); err == nil {
		t.Error("unwritable TMPDIR minted")
	}
}

// ------------------------------------------------------------ waitActive

// TestWaitActiveFaults: a supervisor that never ran reports the nil
// state, and a dead engine times out naming the state it reached.
func TestWaitActiveFaults(t *testing.T) {
	idle := engine.New(engine.Config{
		Identity: "idle b0", URL: "http://127.0.0.1:1",
		Models:   []engine.ModelSpec{{ID: "m"}},
		GPUProbe: gpu.OS,
		Verifier: acceptAllVerifier{},
	})
	if err := waitActive(idle, 50*time.Millisecond); err == nil ||
		!strings.Contains(err.Error(), "after 50ms") {
		t.Errorf("idle supervisor: %v", err)
	}

	dead := newStub(deadStubRoutes)
	defer dead.close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sup := engine.New(engine.Config{
		Identity: "dead b0", URL: dead.url,
		Models:   []engine.ModelSpec{{ID: "m"}},
		GPUProbe: gpu.OS,
		Verifier: acceptAllVerifier{},
	})
	done := make(chan struct{}, 1)
	go func() { _ = sup.Run(ctx); done <- struct{}{} }()
	err := waitActive(sup, 300*time.Millisecond)
	cancel()
	<-done
	if err == nil || !strings.Contains(err.Error(), "after 300ms") {
		t.Errorf("dead engine: %v", err)
	}
}

// ---------------------------------------------------------------- goldens

// TestLoadGoldensArms walks the golden file's every shape.
func TestLoadGoldensArms(t *testing.T) {
	log := discardLaneLog()
	dir := t.TempDir()

	// Missing goldens, no write: a misconfiguration, an error.
	if _, err := loadGoldens(dir, false); err == nil ||
		!strings.Contains(err.Error(), "golden") {
		t.Errorf("missing goldens: %v", err)
	}
	// Missing goldens, write mode: nothing read, both named.
	g, err := loadGoldens(dir, true)
	if err != nil || len(g.loaded) != 2 {
		t.Fatalf("write mode: %v %+v", err, g)
	}

	// The read path: both goldens land.
	if err := os.WriteFile(
		filepath.Join(dir, "template.txt"), []byte("tpl"), 0600,
	); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(
		filepath.Join(dir, "completion.txt"), []byte("cmp"), 0600,
	); err != nil {
		t.Fatal(err)
	}
	g, err = loadGoldens(dir, false)
	if err != nil || string(g.template) != "tpl" ||
		string(g.completion) != "cmp" {
		t.Fatalf("read: %v %+v", err, g)
	}
	// The non-write put and err: nothing to do.
	if err := g.put(log); err != nil {
		t.Errorf("non-write put: %v", err)
	}
	if err := g.err(); err != nil {
		t.Errorf("non-write err: %v", err)
	}

	// The write path: put writes both, err confirms both.
	out := t.TempDir()
	gw := &goldens{dir: out, write: true,
		template: []byte("t"), completion: []byte("c")}
	if err := gw.put(log); err != nil {
		t.Fatalf("put: %v", err)
	}
	if err := gw.err(); err != nil {
		t.Fatalf("err: %v", err)
	}
	// err without a put: the golden was not written.
	gn := &goldens{dir: t.TempDir(), write: true}
	if err := gn.err(); err == nil ||
		!strings.Contains(err.Error(), "was not written") {
		t.Errorf("missing golden: %v", err)
	}

	// put's I/O arms: a read-only parent refuses the mkdir, and a
	// read-only dir refuses the write.
	if os.Geteuid() != 0 {
		ro := t.TempDir()
		if err := os.Chmod(ro, 0500); err != nil {
			t.Fatal(err)
		}
		gro := &goldens{dir: filepath.Join(ro, "sub"), write: true}
		err := gro.put(log)
		_ = os.Chmod(ro, 0700)
		if err == nil {
			t.Error("read-only parent: put succeeded")
		}
		roDir := t.TempDir()
		if err := os.Chmod(roDir, 0500); err != nil {
			t.Fatal(err)
		}
		gwr := &goldens{dir: roDir, write: true}
		err = gwr.put(log)
		_ = os.Chmod(roDir, 0700)
		if err == nil {
			t.Error("read-only dir: put succeeded")
		}
	}
}

// ---------------------------------------------------------------- checks

// answerStub serves one fixed answer on every route.
func answerStub(t *testing.T, body string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, body)
		}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// routeStub serves per-route answers.
func routeStub(t *testing.T, routes map[string]string) string {
	t.Helper()
	mux := http.NewServeMux()
	for path, body := range routes {
		mux.HandleFunc(path, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, body)
		})
	}
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv.URL
}

// TestCheckSlotsArms: the wrong count, the wrong id, and a slot with
// no context.
func TestCheckSlotsArms(t *testing.T) {
	ctx := context.Background()
	if err := checkSlots(ctx,
		answerStub(t, `[{"id":0,"n_ctx":1}]`), 2); err == nil ||
		!strings.Contains(err.Error(), "want 2") {
		t.Errorf("wrong count: %v", err)
	}
	if err := checkSlots(ctx,
		answerStub(t, `[{"id":0,"n_ctx":0},{"id":1,"n_ctx":0}]`),
		2); err == nil || !strings.Contains(err.Error(), "no context") {
		t.Errorf("no context: %v", err)
	}
}

// TestCheckHealthArms: a health that answers but is not ok, and a
// body that does not decode.
func TestCheckHealthArms(t *testing.T) {
	ctx := context.Background()
	if err := checkHealth(ctx,
		answerStub(t, `{"status":"bad"}`)); err == nil ||
		!strings.Contains(err.Error(), `status = "bad"`) {
		t.Errorf("bad status: %v", err)
	}
	if err := checkHealth(ctx, answerStub(t, "not json")); err == nil ||
		!strings.Contains(err.Error(), "decode") {
		t.Errorf("decode: %v", err)
	}
}

// TestCheckCompletionArms: the shape refusals the golden comparison
// sits behind — the wrong choice count, the wrong usage, the missing
// timings — and the write arm.
func TestCheckCompletionArms(t *testing.T) {
	ctx := context.Background()
	if err := checkCompletion(ctx,
		answerStub(t, `{"choices":[]}`), &goldens{}); err == nil ||
		!strings.Contains(err.Error(), "choices = 0") {
		t.Errorf("no choices: %v", err)
	}
	if err := checkCompletion(ctx, answerStub(t,
		`{"choices":[{"message":{"content":"x"}}],`+
			`"usage":{"prompt_tokens":5,"completion_tokens":3}}`),
		&goldens{}); err == nil ||
		!strings.Contains(err.Error(), "usage =") {
		t.Errorf("bad usage: %v", err)
	}
	if err := checkCompletion(ctx, answerStub(t,
		`{"choices":[{"message":{"content":"x"}}],`+
			`"usage":{"prompt_tokens":5,"completion_tokens":16}}`),
		&goldens{}); err == nil ||
		!strings.Contains(err.Error(), "no timings") {
		t.Errorf("no timings: %v", err)
	}
	gold := &goldens{write: true}
	if err := checkCompletion(ctx, answerStub(t,
		`{"choices":[{"message":{"content":"ONCE"}}],`+
			`"usage":{"prompt_tokens":5,"completion_tokens":16},`+
			`"timings":{"prompt_n":1,"prompt_ms":1,`+
			`"prompt_per_second":100}}`), gold); err != nil ||
		string(gold.completion) != "ONCE" {
		t.Errorf("write: %v %q", err, gold.completion)
	}
}

// TestCheckTemplateWriteArm: the write arm captures the rendered
// prompt instead of comparing it.
func TestCheckTemplateWriteArm(t *testing.T) {
	gold := &goldens{write: true}
	if err := checkTemplate(context.Background(),
		routeStub(t, map[string]string{
			"/apply-template": `{"prompt":"stub template"}`,
		}), gold); err != nil || string(gold.template) != "stub template" {
		t.Errorf("write: %v %q", err, gold.template)
	}
}

// TestCheckStreamWriteArm: the stream check's write arm.
func TestCheckStreamWriteArm(t *testing.T) {
	gold := &goldens{write: true}
	if err := checkCompletionStream(context.Background(),
		answerStub(t,
			"data: {\"choices\":[{\"delta\":{\"content\":\"OK\"}}]}\n\n"+
				"data: [DONE]\n\n"), gold); err != nil {
		t.Errorf("write: %v", err)
	}
}

// TestCheckPrefillArms: the timings refusals and the floor.
func TestCheckPrefillArms(t *testing.T) {
	ctx := context.Background()
	if _, err := checkPrefill(ctx, answerStub(t,
		`{"choices":[{"message":{"content":"x"}}],`+
			`"usage":{"prompt_tokens":5,"completion_tokens":16},`+
			`"timings":{"prompt_n":0,"prompt_ms":0}}`)); err == nil ||
		!strings.Contains(err.Error(), "want prompt_n and prompt_ms > 0") {
		t.Errorf("zero timings: %v", err)
	}
	if _, err := checkPrefill(ctx, answerStub(t,
		`{"choices":[{"message":{"content":"x"}}],`+
			`"usage":{"prompt_tokens":5,"completion_tokens":16},`+
			`"timings":{"prompt_n":10,"prompt_ms":100,`+
			`"prompt_per_second":10}}`)); err == nil ||
		!strings.Contains(err.Error(), "floor") {
		t.Errorf("under floor: %v", err)
	}
}

// TestCheckReasoningChoicesArm: the wrong choice count.
func TestCheckReasoningChoicesArm(t *testing.T) {
	if err := checkReasoning(context.Background(),
		answerStub(t, `{"choices":[]}`)); err == nil ||
		!strings.Contains(err.Error(), "choices = 0") {
		t.Errorf("no choices: %v", err)
	}
}

// ------------------------------------------------------------ transport

// TestTransportArms: the request builder's refusals, the non-200
// answers, and the undecodable bodies — across chat, the stream, and
// the two JSON helpers.
func TestTransportArms(t *testing.T) {
	ctx := context.Background()

	// The builder refuses a malformed URL.
	if _, err := chat(ctx, "://bad", "{}"); err == nil {
		t.Error("chat built a bad request")
	}
	if _, err := streamText(ctx, "://bad", "{}"); err == nil {
		t.Error("stream built a bad request")
	}
	if err := getJSON(ctx, "://bad", &struct{}{}); err == nil {
		t.Error("getJSON built a bad request")
	}
	if err := postJSON(ctx, "://bad", "{}", &struct{}{}); err == nil {
		t.Error("postJSON built a bad request")
	}

	// The dead stub: every transport reports the status.
	dead := newStub(deadStubRoutes)
	defer dead.close()
	if _, err := chat(ctx, dead.url, "{}"); err == nil ||
		!strings.Contains(err.Error(), "status 500") {
		t.Errorf("chat status: %v", err)
	}
	if _, err := streamText(ctx, dead.url, "{}"); err == nil ||
		!strings.Contains(err.Error(), "status 500") {
		t.Errorf("stream status: %v", err)
	}
	if err := getJSON(ctx, dead.url+"/health", &struct{}{}); err == nil ||
		!strings.Contains(err.Error(), "status 500") {
		t.Errorf("getJSON status: %v", err)
	}
	if err := postJSON(ctx, dead.url+"/apply-template", "{}",
		&struct{}{}); err == nil ||
		!strings.Contains(err.Error(), "status 500") {
		t.Errorf("postJSON status: %v", err)
	}

	// A 200 that does not decode.
	if _, err := chat(ctx, answerStub(t, "not json"), "{}"); err == nil ||
		!strings.Contains(err.Error(), "decode") {
		t.Errorf("chat decode: %v", err)
	}
	if err := getJSON(ctx, answerStub(t, "not json"),
		&struct{}{}); err == nil ||
		!strings.Contains(err.Error(), "decode") {
		t.Errorf("getJSON decode: %v", err)
	}
	if err := postJSON(ctx, answerStub(t, "not json"), "{}",
		&struct{}{}); err == nil ||
		!strings.Contains(err.Error(), "decode") {
		t.Errorf("postJSON decode: %v", err)
	}

	// The stream's own refusals: a chunk that does not decode, and
	// an end without [DONE].
	if _, err := streamText(ctx, answerStub(t,
		"data: not json\n\n"), "{}"); err == nil ||
		!strings.Contains(err.Error(), "decode chunk") {
		t.Errorf("chunk decode: %v", err)
	}
	if _, err := streamText(ctx, answerStub(t,
		"data: {\"choices\":[]}\n\n"), "{}"); err == nil ||
		!strings.Contains(err.Error(), "without [DONE]") {
		t.Errorf("no DONE: %v", err)
	}
}

// TestRunRealMintFails: the trust path's own dir fails when TMPDIR
// is dead, and the lane stops before any spawn.
func TestRunRealMintFails(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	model := filepath.Join(dir, "model.gguf")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(model, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	goldDir := filepath.Join(dir, "goldens")
	if err := os.MkdirAll(goldDir, 0755); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"template.txt":   "t",
		"completion.txt": "c",
	} {
		if err := os.WriteFile(
			filepath.Join(goldDir, name), []byte(body), 0600,
		); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("TMPDIR", "/nonexistent-tmpdir-xyz")
	err := runReal(&laneConfig{
		llamaBin:  bin,
		model:     model,
		modelID:   pinnedModelID,
		goldenDir: goldDir,
		outDir:    filepath.Join(dir, "out"),
	}, discardLaneLog())
	if err == nil {
		t.Error("dead TMPDIR minted")
	}
}

// TestRunRealStartFails: a llama-server the exec refuses stops the
// lane at the spawn, before any supervisor runs.
func TestRunRealStartFails(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	model := filepath.Join(dir, "model.gguf")
	// Not executable: the exec refuses.
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(model, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	goldDir := filepath.Join(dir, "goldens")
	if err := os.MkdirAll(goldDir, 0755); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"template.txt":   "t",
		"completion.txt": "c",
	} {
		if err := os.WriteFile(
			filepath.Join(goldDir, name), []byte(body), 0600,
		); err != nil {
			t.Fatal(err)
		}
	}
	err := runReal(&laneConfig{
		llamaBin:  bin,
		model:     model,
		modelID:   pinnedModelID,
		goldenDir: goldDir,
		outDir:    filepath.Join(dir, "out"),
	}, discardLaneLog())
	if err == nil || !strings.Contains(err.Error(), "start") {
		t.Errorf("non-executable bin: %v", err)
	}
}

// TestRunRealPutFails: write-golden mode against a read-only golden
// dir — the checks run, and the golden write fails the lane.
func TestRunRealPutFails(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes through 0500 modes")
	}
	dir := t.TempDir()
	model := filepath.Join(dir, "model.gguf")
	if err := os.WriteFile(model, []byte("stub weights"), 0600); err != nil {
		t.Fatal(err)
	}
	// No golden files: write mode reads them as absent, and the
	// put's create hits the read-only dir.
	goldDir := filepath.Join(dir, "goldens")
	if err := os.MkdirAll(goldDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(goldDir, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(goldDir, 0700) })
	cfg := &laneConfig{
		llamaBin:    stubBin(t),
		model:       model,
		modelID:     pinnedModelID,
		goldenDir:   goldDir,
		outDir:      filepath.Join(dir, "out"),
		identity:    "stub-engine",
		writeGolden: true,
		threads:     defaultThreads,
		parallel:    defaultParallel,
		ctx:         defaultCtx,
	}
	err := runReal(cfg, discardLaneLog())
	if err == nil || !strings.Contains(err.Error(), "permission denied") {
		t.Errorf("read-only goldens: %v", err)
	}
}

// TestRunRealPhaseBStartFails: the server script removes its own
// execute bit after the first spawn, so phase B's exec refuses —
// the lane fails between the two phases.
func TestRunRealPhaseBStartFails(t *testing.T) {
	dir := t.TempDir()
	model := filepath.Join(dir, "model.gguf")
	if err := os.WriteFile(model, []byte("stub weights"), 0600); err != nil {
		t.Fatal(err)
	}
	binPath, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "flaky-server")
	script := "#!/bin/sh\nchmod -x \"$0\" 2>/dev/null\nexec " +
		shQuote(binPath) + " -e2elane-stub \"$@\"\n"
	if err := os.WriteFile(bin, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	cfg := &laneConfig{
		llamaBin:  bin,
		model:     model,
		modelID:   pinnedModelID,
		goldenDir: filepath.Join(repoRoot(t), defaultGolden),
		outDir:    t.TempDir(),
		identity:  "stub-engine",
		threads:   defaultThreads,
		parallel:  defaultParallel,
		ctx:       defaultCtx,
	}
	err = runReal(cfg, discardLaneLog())
	if err == nil || !strings.Contains(err.Error(), "start") {
		t.Errorf("phase B start: %v", err)
	}
}

// TestRunSelftestNeedsGoldens: the selftest without the checked-in
// goldens refuses before any stub runs.
func TestRunSelftestNeedsGoldens(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := runSelftest(discardLaneLog()); err == nil ||
		!strings.Contains(err.Error(), "checked-in goldens") {
		t.Errorf("no goldens: %v", err)
	}
}

// TestFinishArms: the report's every exit — all passed, a failed
// check, a golden that was not written, and a report that cannot be
// written.
func TestFinishArms(t *testing.T) {
	log := discardLaneLog()
	dir := t.TempDir()
	gold := &goldens{write: false}

	rep := newReport("id", "model")
	rep.add("ok", nil)
	if err := finish(rep, dir, gold, log); err != nil {
		t.Errorf("all passed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "lane-report.json")); err != nil {
		t.Errorf("report: %v", err)
	}

	rep2 := newReport("id", "model")
	rep2.add("bad", fmt.Errorf("boom"))
	if err := finish(rep2, dir, gold, log); err == nil ||
		!strings.Contains(err.Error(), "1/1 checks failed") {
		t.Errorf("failed: %v", err)
	}

	gw := &goldens{dir: t.TempDir(), write: true}
	if err := finish(newReport("i", "m"), dir, gw, log); err == nil ||
		!strings.Contains(err.Error(), "was not written") {
		t.Errorf("golden err: %v", err)
	}

	if os.Geteuid() != 0 {
		ro := t.TempDir()
		if err := os.Chmod(ro, 0500); err != nil {
			t.Fatal(err)
		}
		err := finish(newReport("i", "m"), ro, gold, log)
		_ = os.Chmod(ro, 0700)
		if err == nil {
			t.Error("read-only out: finish succeeded")
		}
	}
}

// TestLogCaptureArms: the capture's every branch — the ignored
// record, the composers, and the verdict's two shapes.
func TestLogCaptureArms(t *testing.T) {
	c := &logCapture{}
	lg := slog.New(c)
	// A record that is not an unhealthy alert: ignored.
	lg.Info("hello")
	if c.WithAttrs(nil) != c {
		t.Error("WithAttrs did not return the capture")
	}
	if c.WithGroup("g") != c {
		t.Error("WithGroup did not return the capture")
	}
	if c.saidBenchmarkFailed() {
		t.Error("an empty capture claims a benchmark verdict")
	}
	if c.summary() != "none" {
		t.Errorf("summary = %q, want none", c.summary())
	}
	// The alert that names the benchmark: the verdict is present.
	lg.Error("engine unhealthy; serving suspended",
		"problems", "self-benchmark failed: boom")
	if !c.saidBenchmarkFailed() {
		t.Error("the verdict was lost")
	}
	if !strings.Contains(c.summary(), "self-benchmark failed") {
		t.Errorf("summary = %q", c.summary())
	}
}

// TestCheckTransportErrorArms: every check's transport-error arm,
// against the dead stub.
func TestCheckTransportErrorArms(t *testing.T) {
	ctx := context.Background()
	dead := newStub(deadStubRoutes)
	defer dead.close()
	gold := &goldens{}
	if err := checkTemplate(ctx, dead.url, gold); err == nil {
		t.Error("template: dead engine passed")
	}
	if err := checkCompletion(ctx, dead.url, gold); err == nil {
		t.Error("completion: dead engine passed")
	}
	if err := checkCompletionStream(ctx, dead.url, gold); err == nil {
		t.Error("stream: dead engine passed")
	}
	if err := checkSlots(ctx, dead.url, 2); err == nil {
		t.Error("slots: dead engine passed")
	}
	if _, err := checkPrefill(ctx, dead.url); err == nil {
		t.Error("prefill: dead engine passed")
	}
	if err := checkReasoning(ctx, dead.url); err == nil {
		t.Error("reasoning: dead engine passed")
	}
	if err := checkReasoningStream(ctx, dead.url); err == nil {
		t.Error("reasoning stream: dead engine passed")
	}
}

// TestCheckSuccessArms: every check's success arm — the shapes the
// golden comparison accepts.
func TestCheckSuccessArms(t *testing.T) {
	ctx := context.Background()
	gold := &goldens{template: []byte("stub template")}
	if err := checkTemplate(ctx, routeStub(t, map[string]string{
		"/apply-template": `{"prompt":"stub template"}`,
	}), gold); err != nil {
		t.Errorf("template: %v", err)
	}

	gold2 := &goldens{completion: []byte("OK")}
	if err := checkCompletion(ctx, routeStub(t, map[string]string{
		"/v1/chat/completions": `{"choices":[{"message":{"content":"OK"}}],` +
			`"usage":{"prompt_tokens":5,"completion_tokens":16},` +
			`"timings":{"prompt_n":1,"prompt_ms":1,` +
			`"prompt_per_second":100}}`,
	}), gold2); err != nil {
		t.Errorf("completion: %v", err)
	}

	gold3 := &goldens{completion: []byte("OK")}
	sseOK := "data: {\"choices\":[{\"delta\":{\"content\":\"OK\"}}]}\n\n" +
		"data: [DONE]\n\n"
	if err := checkCompletionStream(ctx, routeStub(t, map[string]string{
		"/v1/chat/completions": sseOK,
	}), gold3); err != nil {
		t.Errorf("stream: %v", err)
	}

	// The drift arm: valid usage and timings, content that does not
	// match the golden.
	goldDrift := &goldens{completion: []byte("WRONG")}
	if err := checkCompletion(ctx, routeStub(t, map[string]string{
		"/v1/chat/completions": `{"choices":[{"message":{"content":"OK"}}],` +
			`"usage":{"prompt_tokens":5,"completion_tokens":16},` +
			`"timings":{"prompt_n":1,"prompt_ms":1,` +
			`"prompt_per_second":100}}`,
	}), goldDrift); err == nil ||
		!strings.Contains(err.Error(), "drifted") {
		t.Errorf("drift: %v", err)
	}

	if err := checkReasoning(ctx, routeStub(t, map[string]string{
		"/v1/chat/completions": `{"choices":[{"message":{` +
			`"content":" The end.","reasoning_content":" slot two busy "}}]}`,
	})); err != nil {
		t.Errorf("reasoning: %v", err)
	}

	if err := checkReasoningStream(ctx, routeStub(t, map[string]string{
		"/v1/chat/completions": "data: {\"choices\":[{\"delta\":{" +
			"\"content\":\" The end.\"," +
			"\"reasoning_content\":\" slot two busy \"}}]}\n\n" +
			"data: [DONE]\n\n",
	})); err != nil {
		t.Errorf("reasoning stream: %v", err)
	}
}

// TestTransportDoErrors: the transports' connection failures — a
// port nothing listens on.
func TestTransportDoErrors(t *testing.T) {
	ctx := context.Background()
	const dead = "http://127.0.0.1:1"
	if _, err := chat(ctx, dead, "{}"); err == nil {
		t.Error("chat: refused connection passed")
	}
	if _, err := streamText(ctx, dead, "{}"); err == nil {
		t.Error("stream: refused connection passed")
	}
	if err := getJSON(ctx, dead, &struct{}{}); err == nil {
		t.Error("getJSON: refused connection passed")
	}
	if err := postJSON(ctx, dead, "{}", &struct{}{}); err == nil {
		t.Error("postJSON: refused connection passed")
	}
}
