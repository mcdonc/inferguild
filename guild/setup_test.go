package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func decodeInto(t *testing.T, out string, v any) {
	t.Helper()
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), v); err != nil {
		t.Fatalf("the verb's answer is not JSON (%v): %q", err, out)
	}
}

func TestSetupSchemaIsAConfigTheDaemonBoots(t *testing.T) {
	// The schema example is the contract an agent writes against;
	// it must be a config loadEngineConfig accepts as written.
	path := filepath.Join(t.TempDir(), "engine.json")
	if err := os.WriteFile(
		path, []byte(setupSchemaExample), 0o644,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := loadEngineConfig(path, nil); err != nil {
		t.Fatalf("the schema example is not a bootable config: %v", err)
	}
}

func TestSetupSchemaNamesEveryField(t *testing.T) {
	code, out, _ := execGuild(t, "setup", "schema")
	if code != 0 {
		t.Fatalf("schema exit %d", code)
	}

	fields := []string{
		"identity", "url", "parallel", "models",
		"pause_drain_s", "gpu",
		"api_key", "api_key_file", "health_path",
		"id", "quant", "context", "params",
		"models[].url", "models[].api_key", "models[].api_key_file",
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

func TestSetupProbeReadsModelsAndHint(t *testing.T) {

	t.Setenv("PATH", t.TempDir())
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
	code, out, _ := execGuild(t, "setup", "probe", "--engine-url", srv.URL)
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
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
	t.Setenv("PATH", t.TempDir())
	handler := http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(
				`{"data":[{"id":"/models/only.gguf"}]}`))
		})
	srv := httptest.NewServer(handler)
	defer srv.Close()
	code, out, _ := execGuild(t, "setup", "probe", "--engine-url", srv.URL)
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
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
	code, out, _ := execGuild(t, "setup", "probe", "--engine-url", srv.URL)
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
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
	srv.Close()
	// The scan list is emptied so the refusal is deterministic on
	// any machine: a live engine on a common port must not turn
	// this down-engine test into a discovery (#246).
	old := commonEnginePorts
	commonEnginePorts = nil
	defer func() { commonEnginePorts = old }()
	code, out, _ := execGuild(t, "setup", "probe", "--engine-url", url)
	if code != 1 {
		t.Fatalf("exit %d, want 1", code)
	}
	var res struct {
		Error string `json:"error"`
	}
	decodeInto(t, out, &res)
	if res.Error == "" {
		t.Fatal("the refusal carried no error")
	}
}

func TestSetupProbeRefusalNamesTriedPorts(t *testing.T) {

	dead1 := closedLoopbackURL(t)
	dead2 := closedLoopbackURL(t)
	old := commonEnginePorts
	commonEnginePorts = []int{portOf(t, dead1), portOf(t, dead2)}
	defer func() { commonEnginePorts = old }()
	code, out, _ := execGuild(t, "setup", "probe", "--engine-url", dead2)
	if code != 1 {
		t.Fatalf("exit %d, want 1", code)
	}
	var res struct {
		Error string `json:"error"`
		Tried []int  `json:"ports_tried"`
		Hint  string `json:"hint"`
	}
	decodeInto(t, out, &res)
	if res.Error == "" || res.Hint == "" {
		t.Fatalf("refusal: %+v", res)
	}
	if len(res.Tried) != 1 || res.Tried[0] != portOf(t, dead1) {
		t.Errorf("tried: %v", res.Tried)
	}
}

func TestSetupProbeDiscoversEnginePort(t *testing.T) {

	mux := http.NewServeMux()
	mux.HandleFunc("/v1/models", func(
		w http.ResponseWriter, _ *http.Request,
	) {
		_, _ = w.Write([]byte(`{"data":[{"id":"found-me"}]}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	old := commonEnginePorts
	commonEnginePorts = []int{portOf(t, srv.URL)}
	defer func() { commonEnginePorts = old }()
	dead := closedLoopbackURL(t)
	code, out, _ := execGuild(t, "setup", "probe", "--engine-url", dead)
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	var res setupProbeResult
	decodeInto(t, out, &res)
	if res.EngineURL != srv.URL {
		t.Errorf("engine_url = %s, want %s", res.EngineURL, srv.URL)
	}
	if res.EngineURLRequested != dead {
		t.Errorf("engine_url_requested = %s", res.EngineURLRequested)
	}
	if len(res.Models) != 1 || res.Models[0].ID != "found-me" {
		t.Errorf("models: %+v", res.Models)
	}
}

func TestSetupProbeCarriesContextHint(t *testing.T) {

	handler := http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1/models":
				_, _ = w.Write([]byte(
					`{"data":[{"id":"q4","max_model_len":262144}]}`))
			case "/props":
				_, _ = w.Write([]byte(`{"model_path":""}`))
			}
		})
	srv := httptest.NewServer(handler)
	defer srv.Close()
	code, out, _ := execGuild(t, "setup", "probe", "--engine-url", srv.URL)
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	var res setupProbeResult
	decodeInto(t, out, &res)
	if res.Models[0].ContextHint != 262144 {
		t.Fatalf("context hint: %+v", res.Models[0])
	}
}

func TestSetupProbeLabelsPathHintView(t *testing.T) {

	t.Setenv("PATH", t.TempDir())
	probeWithProps := func(props string) setupProbeResult {
		handler := http.HandlerFunc(
			func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/models":
					_, _ = w.Write([]byte(`{"data":[{"id":"mock"}]}`))
				case "/props":
					_, _ = w.Write([]byte(props))
				}
			})
		srv := httptest.NewServer(handler)
		defer srv.Close()
		code, out, _ := execGuild(t, "setup", "probe",
			"--engine-url", srv.URL)
		if code != 0 {
			t.Fatalf("exit %d", code)
		}
		var res setupProbeResult
		decodeInto(t, out, &res)
		return res
	}
	dir := t.TempDir()
	weights := filepath.Join(dir, "mock.gguf")
	if err := os.WriteFile(weights, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	localProps, err := json.Marshal(map[string]string{
		"model_path": weights,
	})
	if err != nil {
		t.Fatal(err)
	}
	m := probeWithProps(string(localProps)).Models[0]
	if m.PathHint != weights || m.PathHintLocal == nil ||
		!*m.PathHintLocal {
		t.Fatalf("a hint this machine holds: %+v", m)
	}
	m = probeWithProps(
		`{"model_path":"/nonexistent-view/models/mock.gguf"}`).Models[0]
	if m.PathHintLocal == nil || *m.PathHintLocal {
		t.Fatalf("the engine's own view: %+v", m)
	}
	if m.PathHint != "/nonexistent-view/models/mock.gguf" {
		t.Fatalf("the hint changed: %+v", m)
	}
}
