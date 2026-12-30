package main

import (
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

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

func closedLoopbackURL(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, _ *http.Request) {}))
	raw := srv.URL
	srv.Close()
	return raw
}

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
	models, err := probeServed(srv.URL, "")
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

// TestProbeServedStampsAPIKey pins #153's installer half: the probe
// carries the engine credential as an Authorization: Bearer header on
// /v1/models, so a key-protected engine (an Olares box) answers.
func TestProbeServedStampsAPIKey(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			gotAuth = r.Header.Get("Authorization")
			_, _ = w.Write([]byte(`{"data":[{"id":"a"}]}`))
		}))
	defer srv.Close()
	if _, err := probeServed(srv.URL, "sk-test"); err != nil {
		t.Fatal(err)
	}
	if gotAuth != "Bearer sk-test" {
		t.Fatalf("Authorization = %q, want %q", gotAuth, "Bearer sk-test")
	}
}

// TestProbeServedNoKeySendsNoHeader: a probe with no key sends no
// Authorization header, so an open engine is unaffected.
func TestProbeServedNoKeySendsNoHeader(t *testing.T) {
	var sawAuth bool
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			sawAuth = r.Header.Get("Authorization") != ""
			_, _ = w.Write([]byte(`{"data":[{"id":"a"}]}`))
		}))
	defer srv.Close()
	if _, err := probeServed(srv.URL, ""); err != nil {
		t.Fatal(err)
	}
	if sawAuth {
		t.Fatal("a probe with no key sent an Authorization header")
	}
}

// TestProbeServedRedirectIsRefused: the probe's client refuses a
// redirect — an engine is a fixed process, and following one would
// carry the member's credential to an endpoint nobody configured.
func TestProbeServedRedirectIsRefused(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/login", http.StatusFound)
		},
	))
	defer srv.Close()
	_, err := probeServed(srv.URL, "sk-test")
	if err == nil || !strings.Contains(err.Error(),
		"the engine answered a redirect") {
		t.Fatalf("probe err = %v, want the redirect refusal", err)
	}
}

func TestAPIKeyFromEnv(t *testing.T) {
	if got := apiKeyFromEnv(""); got != "" {
		t.Errorf("empty name = %q, want empty", got)
	}
	t.Setenv("GUILD_TEST_PROBE_KEY", "sk-from-env")
	if got := apiKeyFromEnv("GUILD_TEST_PROBE_KEY"); got != "sk-from-env" {
		t.Errorf("set variable = %q, want %q", got, "sk-from-env")
	}
	if got := apiKeyFromEnv("GUILD_TEST_PROBE_UNSET"); got != "" {
		t.Errorf("unset variable = %q, want empty", got)
	}
}

func TestScanEnginePortsSkipsNonEngines(t *testing.T) {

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
	}, "")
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

func writeDownDockerPodmanUp(t *testing.T, source, dest string) {
	t.Helper()
	bin := t.TempDir()
	docker := "#!/bin/sh\nexit 1\n"
	podman := "#!/bin/sh\ncase \"$1\" in\n" +
		"  ps) echo cid123 ;;\n" +
		"  inspect)\n" +
		"    json='[{\"Name\":\"/radiance\",\"Mounts\":['\n" +
		"    json=\"$json\"'{\"Type\":\"bind\",'\n" +
		"    json=\"$json\"'\"Source\":\"" + source + "\",'\n" +
		"    json=\"$json\"'\"Destination\":\"" + dest + "\"}]}]'\n" +
		"    printf '%s' \"$json\" ;;\nesac\n"
	for name, body := range map[string]string{
		"docker": docker,
		"podman": podman,
	} {
		if err := os.WriteFile(
			filepath.Join(bin, name), []byte(body), 0o755,
		); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
}

func TestTranslateEnginePathFallsBackToPodman(t *testing.T) {
	writeDownDockerPodmanUp(t, "/var/lib/radiance/models", "/models")
	host, name, ok := translateEnginePath("/models/qwen4/mock.gguf")
	if !ok {
		t.Fatal("the podman fallback did not translate")
	}
	if host != "/var/lib/radiance/models/qwen4/mock.gguf" {
		t.Fatalf("host %s", host)
	}
	if name != "radiance" {
		t.Fatalf("container %s", name)
	}
}

func TestTranslateEnginePathWithoutRuntime(t *testing.T) {

	t.Setenv("PATH", t.TempDir())
	if _, _, ok := translateEnginePath("/models/x"); ok {
		t.Error("translation succeeded with no runtime on PATH")
	}
}

func TestIsLoopbackHost(t *testing.T) {

	yes := []string{
		"http://localhost:8000", "http://LOCALHOST:8000",
		"http://127.0.0.1:8000", "http://127.0.0.2:9",
		"http://[::1]:8000",
	}
	no := []string{
		"http://example.com:8000", "http://10.0.0.1:8000",
		"http://192.168.1.1:8000", "http://guildhall.example:443",
	}
	for _, raw := range yes {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		if !isLoopbackHost(u) {
			t.Errorf("%s is loopback but reported not", raw)
		}
	}
	for _, raw := range no {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		if isLoopbackHost(u) {
			t.Errorf("%s is not loopback but reported so", raw)
		}
	}
}

// brokenBodyServer answers 200 with a Content-Length it never
// fills, then resets the connection mid-body: the failure of the
// exchange, not of the dial. It reads the request before answering:
// the client has connected and written by then, so the reset lands
// in the read phase. Without that, the reset can race the
// connection's establishment and surface as a dial failure, which
// the scan reads as "nothing listening" and fires on.
func brokenBodyServer(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		buf := make([]byte, 4096)
		_, _ = conn.Read(buf)
		_, _ = conn.Write([]byte(
			"HTTP/1.1 200 OK\r\n" +
				"Content-Length: 50\r\n\r\n{\"data\":"))
		if tcp, ok := conn.(*net.TCPConn); ok {
			_ = tcp.SetLinger(0)
		}
		_ = conn.Close()
	}()
	return "http://" + ln.Addr().String()
}

func TestProbeWithDiscoveryIgnoresMidBodyFailure(t *testing.T) {

	old := commonEnginePorts
	commonEnginePorts = []int{8000}
	defer func() { commonEnginePorts = old }()
	_, discovered, tried, perr := probeWithDiscovery(brokenBodyServer(t), "")
	if perr == nil {
		t.Fatal("the broken body answered without error")
	}
	if discovered != "" || len(tried) != 0 {
		t.Fatalf("the scan fired on a mid-body failure: %s %v",
			discovered, tried)
	}
}

func TestProbeWithDiscoveryIgnoresHTTPErrors(t *testing.T) {

	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		}))
	defer srv.Close()
	old := commonEnginePorts
	commonEnginePorts = []int{8000}
	defer func() { commonEnginePorts = old }()
	_, discovered, tried, perr := probeWithDiscovery(srv.URL, "")
	if perr == nil {
		t.Fatal("the 404 answered without error")
	}
	if discovered != "" || len(tried) != 0 {
		t.Fatalf("the scan fired on an HTTP error: %s %v",
			discovered, tried)
	}
}

// TestProbeServedRejectsMalformedURL: the probe refuses a url the
// http client cannot even build, with the honest error.
func TestProbeServedRejectsMalformedURL(t *testing.T) {
	if _, err := probeServed("://not-a-url", ""); err == nil {
		t.Fatal("a malformed url was not refused")
	}
}
