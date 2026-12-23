package main

// The engine-facts tests (#246): the context hint's reading, the
// port scan's discipline, and the container translation — pure
// matching against synthetic mounts, and the whole translation
// through a fake docker on PATH.

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

// portOf parses a loopback test server's URL down to its port.
func portOf(t *testing.T, rawURL string) int {
	t.Helper()
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatalf("parse %s: %v", rawURL, err)
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatalf("port of %s: %v", rawURL, err)
	}
	return port
}

// closedLoopbackURL boots and immediately closes a test server,
// returning a loopback URL nothing listens on anymore.
func closedLoopbackURL(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, _ *http.Request) {}))
	raw := srv.URL
	srv.Close()
	return raw
}

// writeFakeDocker puts a docker stand-in on PATH answering one
// running container — "radiance" — with the one bind mount the
// test names. The inspect answer is built one quoted piece per
// line, so every line stays inside the column gate.
func writeFakeDocker(t *testing.T, source, dest string) {
	t.Helper()
	bin := t.TempDir()
	script := "#!/bin/sh\ncase \"$1\" in\n" +
		"  ps) echo cid123 ;;\n" +
		"  inspect)\n" +
		"    json='[{\"Name\":\"/radiance\",\"Mounts\":['\n" +
		"    json=\"$json\"'{\"Type\":\"bind\",'\n" +
		"    json=\"$json\"'\"Source\":\"" + source + "\",'\n" +
		"    json=\"$json\"'\"Destination\":\"" + dest + "\"}]}]'\n" +
		"    printf '%s' \"$json\" ;;\nesac\n"
	if err := os.WriteFile(
		filepath.Join(bin, "docker"), []byte(script), 0o755,
	); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
}

func TestContextHintOfReadsNumbersAndStrings(t *testing.T) {
	if got := contextHintOf(float64(262144)); got != 262144 {
		t.Errorf("a JSON number read as %d", got)
	}
	if got := contextHintOf("262144"); got != 262144 {
		t.Errorf("a quoted number read as %d", got)
	}
	if got := contextHintOf(nil); got != 0 {
		t.Errorf("an absent field read as %d", got)
	}
	if got := contextHintOf("big"); got != 0 {
		t.Errorf("garbage read as %d", got)
	}
	if got := contextHintOf(float64(-1)); got != 0 {
		t.Errorf("a negative read as %d", got)
	}
}

func TestProbeServedReadsContext(t *testing.T) {
	handler := http.HandlerFunc(
		func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(
				`{"data":[{"id":"a","max_model_len":262144},` +
					`{"id":"b"},{"id":"c","max_model_len":"8192"}]}`))
		})
	srv := httptest.NewServer(handler)
	defer srv.Close()
	models, err := probeServed(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if len(models) != 3 {
		t.Fatalf("models: %+v", models)
	}
	if models[0].Context != 262144 || models[1].Context != 0 ||
		models[2].Context != 8192 {
		t.Fatalf("contexts: %+v", models)
	}
}

func TestScanEnginePortsSkipsNonEngines(t *testing.T) {
	// A port that answers but serves no model list is passed
	// over; the first that serves one wins, and the tried list
	// keeps the order (#246).
	nonEngine := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		}))
	defer nonEngine.Close()
	engine := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"data":[{"id":"x"}]}`))
		}))
	defer engine.Close()
	u, err := url.Parse("http://127.0.0.1:1")
	if err != nil {
		t.Fatal(err)
	}
	_, found, tried, serr := scanEnginePorts(u, []int{
		portOf(t, nonEngine.URL), portOf(t, engine.URL),
	})
	if serr != nil {
		t.Fatal(serr)
	}
	if found != engine.URL {
		t.Fatalf("found %s, want %s", found, engine.URL)
	}
	if len(tried) != 2 || tried[0] != portOf(t, nonEngine.URL) {
		t.Fatalf("tried: %v", tried)
	}
}

func TestPickMountLongestDestinationWins(t *testing.T) {
	mounts := []containerMount{
		{Container: "wide", Type: "bind",
			Source: "/srv/wide", Destination: "/models"},
		{Container: "deep", Type: "bind",
			Source:      "/var/lib/radiance/models",
			Destination: "/models/qwen4"},
		{Container: "vol", Type: "volume",
			Source: "volname", Destination: "/models"},
	}
	host, name, ok := pickMount("/models/qwen4/mock.gguf", mounts)
	if !ok || host != "/var/lib/radiance/models/mock.gguf" ||
		name != "deep" {
		t.Fatalf("got %s / %s / %v", host, name, ok)
	}
}

func TestPickMountRespectsComponentBoundaries(t *testing.T) {
	mounts := []containerMount{
		{Container: "c", Type: "bind",
			Source: "/srv", Destination: "/models"},
	}
	if _, _, ok := pickMount("/modelsx/f.gguf", mounts); ok {
		t.Error("/modelsx is not under /models")
	}
	if _, _, ok := pickMount("/models", mounts); !ok {
		t.Error("the mount's own path should translate")
	}
	if _, _, ok := pickMount("/models/f", []containerMount{
		{Container: "v", Type: "volume",
			Source: "volname", Destination: "/models"},
	}); ok {
		t.Error("a volume's name is not a host path")
	}
}

func TestTranslateEnginePathThroughFakeDocker(t *testing.T) {
	writeFakeDocker(t, "/var/lib/radiance/models", "/models")
	host, name, ok := translateEnginePath("/models/qwen4/mock.gguf")
	if !ok {
		t.Fatal("the fake container did not translate")
	}
	if host != "/var/lib/radiance/models/qwen4/mock.gguf" {
		t.Fatalf("host %s", host)
	}
	if name != "radiance" {
		t.Fatalf("container %s", name)
	}
}

func TestTranslateEnginePathWithoutRuntime(t *testing.T) {
	// No docker and no podman on PATH: the engine's word stands,
	// and the failure is quiet — translation is a bonus, not a
	// gate (#246).
	t.Setenv("PATH", t.TempDir())
	if _, _, ok := translateEnginePath("/models/x"); ok {
		t.Error("translation succeeded with no runtime on PATH")
	}
}
