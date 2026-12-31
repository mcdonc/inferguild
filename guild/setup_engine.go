package main

// What the engine says about itself, and what this machine says
// about the engine's say-so (#246): the model list with the
// context hint engines state, the port scan a refused URL earns,
// and the container translation that turns the engine's own path
// view into the host's. probe and attach share this machinery;
// the verbs stay in setup.go and attach.go, the facts live here.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/mcdonc/inferguild/guild/internal/mdns"
)

// setupProbeTimeout bounds one HTTP probe of the engine. A health
// endpoint that takes longer is a wrong URL or a wedged engine —
// both are intake failures, not waits.
const setupProbeTimeout = 5 * time.Second

// servedModel is one entry of the engine's /v1/models list: the id
// and the context window the engine states for it. Context is 0
// when the engine says nothing — a hint the engine did not give is
// not one to invent.
type servedModel struct {
	ID      string
	Context int
}

func probeServed(base, apiKey string) ([]servedModel, error) {
	var doc struct {
		Data []struct {
			ID          string `json:"id"`
			MaxModelLen any    `json:"max_model_len"`
		} `json:"data"`
	}
	if err := setupGetJSON(base+"/v1/models", &doc, apiKey); err != nil {
		return nil, fmt.Errorf("probe %s: %w", base+"/v1/models", err)
	}
	models := make([]servedModel, 0, len(doc.Data))
	for _, m := range doc.Data {
		if m.ID == "" {
			continue
		}
		models = append(models, servedModel{
			ID:      m.ID,
			Context: contextHintOf(m.MaxModelLen),
		})
	}
	if len(models) == 0 {
		return nil, fmt.Errorf(
			"probe %s: the engine serves no models — is it fully started?",
			base+"/v1/models",
		)
	}
	return models, nil
}

func contextHintOf(v any) int {
	switch n := v.(type) {
	case float64:
		if n > 0 {
			return int(n)
		}
	case string:
		if parsed, err := strconv.Atoi(n); err == nil && parsed > 0 {
			return parsed
		}
	}
	return 0
}

// commonEnginePorts are the ports engines in the wild listen on by
// default: vLLM's 8000, llama-server's 8080, the 8081 neighbor,
// Ollama's 11434, LM Studio's 1234. A refused connection on
// loopback scans them — the member's engine is up, and the port in
// the URL is the friction (#246).
var commonEnginePorts = []int{8000, 8080, 8081, 11434, 1234}

func enginePortHint() string {
	ports := make([]string, 0, len(commonEnginePorts))
	for _, p := range commonEnginePorts {
		ports = append(ports, strconv.Itoa(p))
	}
	return "check what listens — ss -tlnp on Linux, " +
		"lsof -iTCP -sTCP:LISTEN -P on macOS — and find the " +
		"engine's port (the defaults are " +
		strings.Join(ports, ", ") + ")"
}

// isLoopbackEngineURL reports whether an engine URL points at this
// machine — the shape the intake's gpu warning keys on: a loopback
// engine is probed honestly, a remote one is a serving box the
// declaration must describe (#481). hostOf does the scheme-prefix
// and parse work; a URL that names no host reads remote.
func isLoopbackEngineURL(engineURL string) bool {
	host := hostOf(engineURL)
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func isLoopbackHost(u *url.URL) bool {
	host := u.Hostname()
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// isDialFailure reports whether err is a connection-setup failure:
// the dial itself refused, nothing listening. A failure later in
// the exchange is not one — a read that broke mid-body, an HTTP
// status, a malformed answer — because the URL named an endpoint
// that answered, and substituting another engine's facts on a
// mid-body failure is the wrong-engine swap the scan must never
// make.
func isDialFailure(err error) bool {
	var opErr *net.OpError
	if !errors.As(err, &opErr) {
		return false
	}
	return opErr.Op == "dial"
}

func scanEnginePorts(
	u *url.URL, ports []int, apiKey string,
) (models []servedModel, found string, tried []int, err error) {
	exclude := 0
	if p, perr := strconv.Atoi(u.Port()); perr == nil {
		exclude = p
	}
	for _, port := range ports {
		if port == exclude {
			continue
		}
		tried = append(tried, port)
		// The path prefix survives the correction — an engine
		// behind /api stays behind /api on the new port. Userinfo
		// and query do not: the credential travels in a header,
		// never the URL, and an engine URL carries no query.
		candidate := u.Scheme + "://" +
			net.JoinHostPort(u.Hostname(), strconv.Itoa(port)) +
			u.EscapedPath()
		served, perr := probeServed(candidate, apiKey)
		if perr == nil {
			return served, candidate, tried, nil
		}
	}
	return nil, "", tried, fmt.Errorf(
		"no engine answered on %s (tried %v)", u.Hostname(), tried)
}

func probeWithDiscovery(base, apiKey string) (
	models []servedModel, discovered string, tried []int, err error,
) {
	models, err = probeServed(base, apiKey)
	if err == nil {
		return models, "", nil, nil
	}
	u, uerr := url.Parse(base)
	if uerr != nil || !isLoopbackHost(u) || !isDialFailure(err) {
		return nil, "", nil, err
	}
	served, found, ports, serr := scanEnginePorts(u, commonEnginePorts, apiKey)
	if serr != nil {
		return nil, "", ports, err
	}
	return served, found, ports, nil
}

func probeProps(base, apiKey string) string {
	var doc struct {
		ModelPath string `json:"model_path"`
	}
	if err := setupGetJSON(base+"/props", &doc, apiKey); err != nil {
		return ""
	}
	return doc.ModelPath
}

// apiKeyFromEnv resolves the engine credential named by the
// --engine-api-key-env flag. An empty name, or a variable holding
// nothing, yields an empty key: the probe then sends no header, which
// is correct for an open engine.
func apiKeyFromEnv(name string) string {
	if name == "" {
		return ""
	}
	return os.Getenv(name)
}

// noRedirect refuses a redirect on the probe's engine calls: an
// engine is a fixed process, named by the url the member typed, and a
// redirect means the url is wrong or a proxy fronts it. Following one
// would carry the member's credential to an endpoint nobody
// configured.
func noRedirect(
	req *http.Request, _ []*http.Request,
) error {
	return fmt.Errorf(
		"the engine answered a redirect to %s — the probe needs the "+
			"url the engine serves; a redirect is a misconfiguration",
		req.URL)
}

func setupGetJSON(url string, v any, apiKey string) error {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	client := &http.Client{
		Timeout: setupProbeTimeout,
		// #522: the probed url may carry an mDNS host; the setup
		// verb's dialer resolves it over the LAN before the system
		// resolver gets it.
		CheckRedirect: noRedirect,
		Transport:     mdns.Transport(),
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if err := json.Unmarshal(body, v); err != nil {
		return fmt.Errorf("the answer is not JSON: %w", err)
	}
	return nil
}

// containerMount is one volume mount of a running container, in
// docker inspect's shape: the mount's type, the host source, the
// container's destination, and the container's name. Only bind
// mounts carry a host path.
type containerMount struct {
	Container   string
	Type        string
	Source      string
	Destination string
}

func runningContainerMounts() ([]containerMount, error) {
	ctx, cancel := context.WithTimeout(
		context.Background(), setupProbeTimeout)
	defer cancel()
	var tool string
	var ids []string
	var failures []string
	for _, cand := range []string{"docker", "podman"} {
		if _, lookErr := exec.LookPath(cand); lookErr != nil {
			continue
		}
		out, psErr := exec.CommandContext(
			ctx, cand, "ps", "-q").Output()
		if psErr != nil {
			failures = append(failures,
				fmt.Sprintf("%s ps: %v", cand, psErr))
			continue
		}
		tool, ids = cand, strings.Fields(string(out))
		break
	}
	if tool == "" {
		if len(failures) > 0 {
			return nil, errors.New(strings.Join(failures, "; "))
		}
		return nil, fmt.Errorf(
			"neither docker nor podman is on PATH")
	}
	if len(ids) == 0 {
		return nil, nil
	}
	args := append([]string{"inspect"}, ids...)
	out, err := exec.CommandContext(ctx, tool, args...).Output()
	if err != nil {
		return nil, fmt.Errorf("%s inspect: %w", tool, err)
	}
	var docs []struct {
		Name   string `json:"Name"`
		Mounts []struct {
			Type        string `json:"Type"`
			Source      string `json:"Source"`
			Destination string `json:"Destination"`
		} `json:"Mounts"`
	}
	if err := json.Unmarshal(out, &docs); err != nil {
		return nil, fmt.Errorf("parse %s inspect: %w", tool, err)
	}
	var mounts []containerMount
	for _, doc := range docs {
		for _, m := range doc.Mounts {
			mounts = append(mounts, containerMount{
				Container:   strings.TrimPrefix(doc.Name, "/"),
				Type:        m.Type,
				Source:      m.Source,
				Destination: m.Destination,
			})
		}
	}
	return mounts, nil
}

func translateEnginePath(
	enginePath string,
) (hostPath, container string, ok bool) {
	mounts, err := runningContainerMounts()
	if err != nil || len(mounts) == 0 {
		return "", "", false
	}
	return pickMount(enginePath, mounts)
}

func pickMount(
	enginePath string, mounts []containerMount,
) (hostPath, container string, ok bool) {
	best, bestName, bestLen := "", "", -1
	for _, m := range mounts {
		if m.Type != "bind" || m.Source == "" || m.Destination == "" {
			continue
		}
		if len(m.Destination) <= bestLen {
			continue
		}
		rel, err := filepath.Rel(m.Destination, enginePath)
		if err != nil || rel == ".." ||
			strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		best = filepath.Join(m.Source, rel)
		bestName = m.Container
		bestLen = len(m.Destination)
	}
	if bestLen < 0 {
		return "", "", false
	}
	return best, bestName, true
}

// engineContext is the derivation's answer (#246's dropped
// context): the context the engine states for the model, the URL
// it answered at, whether the served list carried the model at
// all, the ports a refused scan tried, and the failure when the
// engine never answered.
type engineContext struct {
	context  int
	answered string
	found    bool
	tried    []int
	err      error
}

func deriveEngineContext(engineURL, model, apiKey string) engineContext {
	models, discovered, tried, err := probeWithDiscovery(engineURL, apiKey)
	if err != nil {
		return engineContext{tried: tried, err: err}
	}
	answered := engineURL
	if discovered != "" {
		answered = discovered
	}
	for _, m := range models {
		if m.ID != model {
			continue
		}
		return engineContext{
			context: m.Context, answered: answered, found: true,
		}
	}
	return engineContext{answered: answered}
}
