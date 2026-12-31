// Package engine supervises the daemon's inference engine: an
// OpenAI-compatible server the member already runs — llama.cpp's
// llama-server, vLLM, Radiance, Ollama, oMLX; the mock engine in
// development. Attach-only (#110): the daemon wraps the class, not
// the instance (DESIGN: node anatomy), but it never spawns one —
// health is probed, the process is someone else's. The model→URL
// map (#81) covers both attached shapes: a model per engine process
// (vLLM — several base URLs) and several ids behind one port
// (Radiance's swap-on-demand fleet).
//
// One advertisement comes out. The supervisor's word is health, in
// two depths: the shallow probe (GET the health path — /health by
// default, Config.HealthPath when the engine answers elsewhere —
// and GET /slots; the
// engine's own slot reporting is the admission signal §3 names; an
// engine that speaks no /slots advertises its configured
// concurrency, #82) and the self-benchmark — a timed short
// generation through the engine, DESIGN's "gates on a
// self-benchmark, not the nameplate". Both must pass before the
// node may advertise active; a broken engine flips the node to
// unhealthy and alerts the member instead of failing mid-job. The
// advertisement's GPU label is assembled the same way — the
// engine's own device report where it offers one, a probe over OS
// facts otherwise — never a nameplate guess (#21); queue.depth is
// stamped by the dialer's session per frame, from its own job
// book. The engine never links in: no cgo, the daemon stays a
// static binary.
package engine

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mcdonc/inferguild/guild/internal/gpu"
	"github.com/mcdonc/inferguild/guild/internal/mdns"
	"github.com/mcdonc/inferguild/protocol"
)

// Defaults. Health every 5s; the self-benchmark every 10 minutes (a
// benchmark is real work on the member's GPU, not something to
// repeat per heartbeat); each HTTP request bounded by
// RequestTimeout. Every one is injectable through Config so tests
// run in milliseconds.
const (
	DefaultHealthInterval = 5 * time.Second
	DefaultBenchInterval  = 10 * time.Minute

	DefaultRequestTimeout = 10 * time.Second
	DefaultBenchTimeout   = 60 * time.Second
)

// DefaultHealthPath is the shallow probe's path when the config
// states none (#505): the contract's /health. K8s-shaped engines
// answer /healthz instead; Config.HealthPath names the path the
// engine serves and the probe follows it.
const DefaultHealthPath = "/health"

// Verifier is the catalog-verification gate (#43, PROTOCOL.md §4):
// the daemon's half of the trust boundary. Every path that would
// advertise or resolve a model for a job consults it, and every
// answer is fail-closed — an unverified model is never advertised,
// never resolvable for a job, whatever the engine's own health
// says. verify.Store implements it; the interface is local so this
// package keeps no import of the verifier (the same shape as
// hub.Catalog).
type Verifier interface {
	// Verified reports model's verification: the manifest digest the
	// advertisement carries (§3's models[].digest — empty at the
	// declared rung, #84: no artifact was hashed), and the assurance
	// rung the advertisement claims (§3's models[].assurance).
	// Pure cache read — the heartbeat calls it every few seconds,
	// and hashing is once per container.
	Verified(model string) (digest, assurance string, ok bool)

	// Generation is the current verification generation; Wait blocks
	// until it passes gen or ctx ends. The probe loop waits here, so
	// a catalog arriving mid-run flips the advertisement without a
	// restart.
	Generation() uint64
	Wait(ctx context.Context, gen uint64) bool
}

// ModelSpec is one model the daemon is configured to serve. Phase 0
// is static: the list comes from config, chosen at install (DESIGN:
// "Who decides what loads"). ID and the URL map (#81) are the
// serving facts; the hash lane's Container/Path pair (#89) is the
// optional verification upgrade — the slots are the engine's (#82),
// Config.Parallel, never the model's. Quant and Context are the
// member's claimed serving facts (§11, #119): the proposal lane
// carries them verbatim — the one technical words the member types,
// policed by the runtime gates, never by the founder's eye — and a
// model the catalog already carries needs neither.
type ModelSpec struct {
	ID string `json:"id"` // capacity models[].id
	// this model's engine base URL; empty resolves to the shared
	// Config.URL (#81)
	URL string `json:"url"`

	// APIKey is the credential this model's engine process demands
	// (#153), resolved at config load: the model's own api_key, else
	// its api_key_file, else the config's top-level api_key, else its
	// top-level api_key_file. A $VAR api_key is interpolated. Empty
	// means the engine takes no credential and the beadle stamps no
	// header. It is transport detail, the same class as URL: it never
	// enters the advertisement, the proposal, or any wire frame.
	APIKey string `json:"api_key,omitempty"`

	// APIKeyFile names a file holding this model's engine credential,
	// read at config load and trimmed of surrounding whitespace. It is
	// the file counterpart of APIKey: when both stand on the same
	// level, api_key wins. Like APIKey it is transport detail and
	// never goes on the wire.
	APIKeyFile string `json:"api_key_file,omitempty"`

	// Container is the hash lane (#89): the catalog artifact set's
	// format the member's engine loads — "safetensors" (the index
	// plus its shards), "rad" (one .rad container), or "gguf" (one
	// container file). Path names the directory the container lies
	// in (an HF snapshot directory, say), and the daemon hashes
	// every file the signed set names inside it — in place, never
	// fetched: the engine already holds the weights, and the ad
	// then claims hash-verified with the set's manifest digest
	// instead of the declared rung's word alone. Empty keeps the
	// plain attach lanes: no path is the declared rung, a path
	// without a container hashes the entry's top-level files.
	Container string `json:"container"`
	Path      string `json:"path"`
	// File names the one container inside Path when the directory
	// holds several of the format (#421); empty keeps the
	// exactly-one rule. A bare file name, never a path.
	File string `json:"file,omitempty"`

	// Quant and Context are the proposal's claimed serving facts
	// (§11): what quantization the member says this id serves and
	// how wide its window is. Only the proposal lane reads them —
	// a model the catalog already carries is drafted by the
	// founder's file, and the runtime gates police the claim.
	Quant   string `json:"quant"`
	Context int    `json:"context"`
}

// Supervisor runs the engine and owns the daemon's half of the
// capacity advertisement: state, models, slots, and the benchmark
// rate. Create with New, run with Run, hand Capacity to the dialer,
// and forward Changes to the dialer's out-of-band advertisement.
type Supervisor struct {
	cfg  Config
	log  *slog.Logger
	http *http.Client

	endpoints []endpoint

	mu             sync.Mutex // guards the fields below
	state          string     // protocol.NodeStateUnhealthy or NodeStateActive
	problems       []string   // the state's reasons, in log order
	healthProblems []string
	models         []protocol.ModelSlot
	bench          map[string]float64
	benchOK        bool
	benchErr       string
	// the first reported engine device; zero when none reports
	device gpu.Device
	// the advertisement's engine.version (#83): probed from the engine on
	// every probe
	engineVersion string
	// the node's admission capacity (#381, per endpoint #403):
	// one slot count per resolved endpoint URL, refreshed by every
	// probe that hears that endpoint's own answer. The dialer's
	// session pools its job gate on this map, so a burst for one
	// model can spend only its own endpoint's count. An endpoint
	// that stays silent keeps its last known count: the node is
	// unhealthy on the same probe when an endpoint is down, and a
	// count that flopped to zero would be a second opinion nobody
	// asked for. Empty until the first healthy probe.
	epSlots map[string]int

	// The advertisement's engine.family and engine.mode (#83) —
	// config-derived and immutable for the process's life: the family
	// is Identity's first field, the mode attached. The version is
	// the mu-held field above because it is re-read from the engine
	// on every probe.
	identityFamily string
	identityMode   string

	// Pause state (issue #22): the supervisor is the effects half
	// of the pause authority — it stops and restarts serving on
	// command. The pause is the member's own: `guild pause` sets it,
	// `guild resume` lifts it, and nothing automatic touches it
	// (#310). The engine is not ours to stop — pause retires the
	// benchmark and flips the advertisement's state, and the health
	// probe keeps the facts current. runCtx is Run's context,
	// stored so Resume — called from the authority's
	// transition goroutine, not Run's loop — can run a probe at
	// once.
	paused bool
	runCtx context.Context

	changes chan struct{}
	benchMu sync.Mutex // one benchmark attempt at a time
}

// endpoint is one probed engine URL. The map's models group by
// resolved URL (#81): ids sharing a URL share its probe and its
// slot counts, and a process-per-model engine (vLLM) is one
// endpoint per URL. parallel is the endpoint's slots_free fallback
// (#82): the configured engine concurrency.
type endpoint struct {
	baseURL  string
	parallel int
	apiKey   string // the endpoint's resolved credential (#153), from its models
	models   []ModelSpec
}

// errEmptyBody marks a response whose body carried no answer at
// all — the decode of an empty or whitespace-only body, after the
// status check passed. It is distinct from the transport's io.EOF
// on purpose: a connection that dies before answering also
// unwraps to io.EOF, and a health probe must not wave that
// through. The sentinel says where the error came from — the body,
// not the wire.
var errEmptyBody = errors.New("empty body")

// errRefusedCredentials marks an engine that answered 401 or 403
// (#153): the member's api_key is wrong or rotated. It is its own
// unhealthy reason, not a generic flap, because the guildhall sees
// nothing of the engine's auth and only the member can fix it. The
// message is what the journal and `beadle status` carry.
var errRefusedCredentials = errors.New("engine refused credentials")

// noRedirect refuses redirects on engine calls, for the client New
// builds. An engine is a fixed process, named by its url; a redirect
// means the url is wrong or a proxy fronts it, and following one
// would carry the member's credential to an endpoint nobody
// configured.
func noRedirect(
	req *http.Request, _ []*http.Request,
) error {
	return fmt.Errorf(
		"the engine answered a redirect to %s — an engine is a fixed "+
			"process; name the url it serves", req.URL)
}

// slotProbe is one endpoint's /slots answer, trimmed to the two
// counts the daemon uses. total is the slot count: the admission
// capacity that endpoint's job-gate pool is sized by (#381, per
// endpoint #403). free is the not-processing count: the
// advertisement's slots_free, the KV-cache proxy §3 names. Both −1
// mean the engine speaks no /slots, and every consumer falls back
// to the configured parallel (#82).
type slotProbe struct {
	total int
	free  int
}

// New builds a Supervisor. It starts nothing — Run does.
func New(cfg Config) *Supervisor {
	cfg.setDefaults()
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}
	family, version := protocol.ParseEngineIdentity(cfg.Identity)
	return &Supervisor{
		cfg: cfg,
		log: cfg.Log,
		// The engine's url may name the engine by an mDNS host (the
		// .local name an appliance answers under, #522): the probes'
		// dialer resolves such names over the LAN before the system
		// resolver gets them.
		http: &http.Client{
			CheckRedirect: noRedirect,
			Transport:     mdns.Transport(),
		},
		state:   protocol.NodeStateUnhealthy,
		changes: make(chan struct{}, 1),

		identityFamily: family,
		identityMode:   protocol.EngineModeAttached,
		engineVersion:  version,
	}
}

// Run supervises until ctx is done: the health probe and the
// self-benchmark. A configuration error returns before anything
// starts; after that Run returns only ctx.Err().
func (s *Supervisor) Run(ctx context.Context) error {
	if err := s.cfg.validate(); err != nil {
		return err
	}
	// runCtx is Resume's reach for an immediate probe (the effects
	// goroutine has no ctx of its own); endpoints derive under the
	// lock for the race detector's benefit, as below.
	s.mu.Lock()
	s.runCtx = ctx
	s.endpoints = s.deriveEndpoints()
	s.epSlots = make(map[string]int, len(s.endpoints))
	s.mu.Unlock()
	// The verifier's watch (#89): a catalog landing (or a container
	// hash finishing) changes the verified set, and the next probe is
	// what turns that into advertisement content.
	go s.watchVerify(ctx)

	s.probe(ctx) // immediate first probe; the startup benchmark rides it
	healthT := time.NewTicker(s.cfg.HealthInterval)
	defer healthT.Stop()
	benchT := time.NewTicker(s.cfg.BenchInterval)
	defer benchT.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-healthT.C:
			s.probe(ctx)
		case <-benchT.C:
			go s.benchmark(ctx)
		}
	}
}

func (s *Supervisor) watchVerify(ctx context.Context) {
	gen := s.cfg.Verifier.Generation()
	for s.cfg.Verifier.Wait(ctx, gen) {
		gen = s.cfg.Verifier.Generation()
		s.probe(ctx)
	}
}

func (s *Supervisor) deriveEndpoints() []endpoint {
	// The map (#81): models grouped by resolved URL — the model's
	// own, else the shared one (first-seen order preserved).
	// parallel is the endpoint's engine-level concurrency fallback
	// (#82): the config's Parallel covers an engine that speaks no
	// /slots, whatever ids it serves.
	eps := make([]endpoint, 0, len(s.cfg.Models))
	idx := map[string]int{}
	for _, m := range s.cfg.Models {
		u := m.URL
		if u == "" {
			u = s.cfg.URL
		}
		// All trailing slashes go, not just one: http://x:8000// must
		// group with http://x:8000 (one engine, one probe), and the
		// scheme's // is safe — TrimRight only eats from the end.
		u = strings.TrimRight(u, "/")
		if i, ok := idx[u]; ok {
			eps[i].models = append(eps[i].models, m)
			continue
		}
		idx[u] = len(eps)
		eps = append(
			eps,
			endpoint{
				baseURL:  u,
				parallel: s.cfg.Parallel,
				apiKey:   m.APIKey,
				models:   []ModelSpec{m},
			},
		)
	}
	return eps
}

func (s *Supervisor) probe(ctx context.Context) {
	if s.probesSuppressed() {
		return
	}
	models, problems, device, epCounts := s.scanEndpoints(ctx)
	version := s.effectiveEngineVersion(ctx)

	s.mu.Lock()
	if s.probesSuppressedLocked() {
		// A pause landed while this probe's HTTP was in flight: its
		// findings describe an engine the pause is killing, and
		// applying them would repopulate the advertisement's models
		// after the pause emptied them. The entry check above races
		// exactly this window; under the lock the pause's writes are
		// ordered with the probe's, so this one cannot miss.
		s.mu.Unlock()
		return
	}
	s.healthProblems = problems
	if len(problems) > 0 {
		s.bench, s.benchOK, s.benchErr = nil, false, ""
	}
	changed := !slices.Equal(s.models, models) || s.device != device ||
		s.engineVersion != version
	// A moved verified set invalidates the benchmark too (#43): the
	// rates measured the verified set as it was — a model that just
	// verified has no rate, and a model that lost verification has a
	// rate for a model that may no longer serve. Keyed on identity
	// (id + digest), never on the live slot counts: slots move with
	// every job the engine serves, and a slot-count change is not a
	// reason to un-prove the node — a rate measured an hour ago is
	// still the rate of the same verified artifact. Without this
	// keying, a serving node flaps unhealthy under load: every slot
	// movement would drop the bench, recompute would read "not yet
	// passed", and §3 would bar routing until the re-bench landed.
	if !slices.EqualFunc(
		s.models, models,
		func(a, b protocol.ModelSlot) bool {
			return a.ID == b.ID && a.Digest == b.Digest
		},
	) || s.device != device {
		s.bench, s.benchOK, s.benchErr = nil, false, ""
	}
	s.models = models
	s.device = device
	s.engineVersion = version
	// Per endpoint (#403), the same honesty the node-level number
	// kept: a silent scan keeps every count at its last known value
	// — the node is unhealthy on the same probe when the endpoints
	// are down, and an engine that reports no positive room
	// advertises none either way, so a zero never overwrites the
	// last known. A positive count is a real move (the fallback
	// never reads below one).
	for k, n := range epCounts {
		if n > 0 {
			s.epSlots[k] = n
		}
	}
	s.mu.Unlock()
	s.recompute(changed)

	if len(problems) == 0 && !s.benchPassed() {
		// Healthy but unproven: the startup benchmark and the
		// post-recovery re-benchmark both ride this trigger. The
		// TryLock inside bench keeps attempts from piling up.
		go s.benchmark(ctx)
	}
}

// scanEndpoints probes every endpoint once and gathers the
// advertisement's pieces: the verified model slots, the health
// problems, the first reported device, and each endpoint's own
// admission count (see Slots). Endpoints that fail their probe
// contribute no count — the last known stands in probe's merge.
func (s *Supervisor) scanEndpoints(
	ctx context.Context,
) (
	models []protocol.ModelSlot,
	problems []string,
	device gpu.Device,
	epCounts map[string]int,
) {
	epCounts = make(map[string]int, len(s.endpoints))
	for _, ep := range s.endpoints {
		sp, dev, err := s.probeEndpoint(ctx, ep.baseURL, ep.apiKey)
		if err != nil {
			problems = append(
				problems,
				fmt.Sprintf("engine at %s: %v", ep.baseURL, err),
			)
			continue
		}
		if device == (gpu.Device{}) && dev != (gpu.Device{}) {
			device = dev
		}
		// The endpoint's admission capacity (#381) is its own count
		// (#403): the gate pools per endpoint, so a burst for one
		// model can spend only this endpoint's budget — a sum or a
		// node-level max would let it over-drive a smaller endpoint
		// by the others' counts.
		n := ep.parallel // the fallback: engine speaks no /slots (#82)
		if sp.total >= 0 {
			n = sp.total
		}
		epCounts[ep.baseURL] = n
		models = append(
			models,
			s.verifiedSlots(sp.free, ep.parallel, ep.models)...)
	}
	slices.SortFunc(
		models,
		func(a, b protocol.ModelSlot) int {
			return cmp.Compare(a.ID, b.ID)
		},
	)
	return models, problems, device, epCounts
}

func (s *Supervisor) verifiedSlots(
	free, parallel int,
	ms []ModelSpec,
) []protocol.ModelSlot {
	var slots []protocol.ModelSlot
	for _, m := range ms {
		digest, assurance, ok := s.cfg.Verifier.Verified(m.ID)
		if !ok {
			continue
		}
		n := parallel // fallback: no /slots answer, no jobs yet
		if free >= 0 {
			n = free
		}
		slots = append(
			slots,
			protocol.ModelSlot{
				ID:        m.ID,
				Digest:    digest,
				Assurance: assurance,
				SlotsFree: n,
			},
		)
	}
	return slots
}

func (s *Supervisor) probeEndpoint(
	ctx context.Context,
	baseURL, apiKey string,
) (sp slotProbe, dev gpu.Device, err error) {
	var health struct {
		Status string `json:"status"`
		Device *struct {
			Name    string `json:"name"`
			Backend string `json:"backend"`
		} `json:"device"`
	}
	if err := s.getJSON(
		ctx,
		http.MethodGet,
		baseURL+s.cfg.HealthPath,
		apiKey,
		&health,
	); err != nil {
		// The health answer is the 200 itself. The contract's table
		// says the body may carry a device report, and vLLM (a named
		// engine) answers 200 with no body at all. An empty body is
		// not a health failure: there is no device report, and the OS
		// probe labels the node. A broken answer — truncated, wrong
		// shape, or a connection that dies before answering — is a
		// different error and still fails the probe. The sentinel
		// says where the error came from: the empty-body case is the
		// only one the probe forgives.
		if !errors.Is(err, errEmptyBody) {
			return slotProbe{}, gpu.Device{}, fmt.Errorf("health probe: %w", err)
		}
	}
	if health.Device != nil {
		dev = gpu.Device{
			Name:    health.Device.Name,
			Backend: health.Device.Backend,
		}
	}
	var slots []struct {
		IsProcessing bool `json:"is_processing"`
	}
	if err := s.getJSON(
		ctx,
		http.MethodGet,
		baseURL+"/slots",
		apiKey,
		&slots,
	); err != nil {
		return slotProbe{total: -1, free: -1}, dev, nil // healthy; slots unknown
	}
	sp.total = len(slots)
	for _, sl := range slots {
		if !sl.IsProcessing {
			sp.free++
		}
	}
	return sp, dev, nil
}

func (s *Supervisor) getJSON(
	ctx context.Context,
	method, url, apiKey string,
	out any,
) error {
	ctx, cancel := context.WithTimeout(ctx, s.cfg.RequestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, url, nil)
	if err != nil {
		return err
	}
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := s.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized ||
		resp.StatusCode == http.StatusForbidden {
		return errRefusedCredentials
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("status %s", resp.Status)
	}
	if out == nil {
		return nil
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		// An empty or whitespace-only body is the contract's
		// silence, not a broken answer: mark it with the sentinel so
		// callers can forgive it, and keep every other decode error
		// (including the transport's own EOF, which unwraps from the
		// client's error too) as-is.
		if errors.Is(err, io.EOF) {
			return errEmptyBody
		}
		return err
	}
	return nil
}

func (s *Supervisor) recompute(contentChanged bool) {
	s.mu.Lock()
	problems := append([]string(nil), s.healthProblems...)
	state := protocol.NodeStateUnhealthy
	if s.paused {
		// A pause out-ranks the derived state (issue #22, §3's
		// guarantee): the node says paused whatever the engine's
		// last word was. Bench problems don't matter while paused — the
		// benchmark is off, and it re-proves itself before active
		// returns; health problems are not (an engine that is down
		// while paused is still the member's to know about).
		state = protocol.NodeStatePaused
	} else {
		if s.benchErr != "" {
			problems = append(problems, "self-benchmark failed: "+s.benchErr)
		} else if !s.benchOK {
			problems = append(problems, "self-benchmark not yet passed")
		}
		if len(problems) == 0 {
			state = protocol.NodeStateActive
		}
	}
	prevState, prevProblems := s.state, s.problems
	s.state = state
	s.problems = problems
	// Startup's "not yet passed" is not an alarm: a node boots
	// unhealthy until it proves itself, and the member does not
	// need an error line for that.
	alarm := len(s.healthProblems) > 0 || s.benchErr != ""
	paused := s.paused
	s.mu.Unlock()

	if !slices.Equal(problems, prevProblems) {
		switch {
		case alarm:
			s.log.Error(
				"engine unhealthy; serving suspended — check the engine",
				"problems",
				strings.Join(problems, "; "),
			)
		case len(problems) == 0 && !paused:
			// While paused an empty problem list is not "serving":
			// the pause's own line said what stopped, and the member
			// does not need a contradictory one.
			s.log.Info("engine healthy; serving")
		}
	}
	if prevState == state && !contentChanged {
		return
	}
	select {
	case s.changes <- struct{}{}:
	default: // a change notification is already pending — coalesced
	}
}

// Capacity builds the advertisement the dialer sends: the
// supervisor's honest facts — state, models with slots, the
// benchmark rate — plus the GPU label from Config.GPUProbe over
// the engine-reported device (issue #21: the umbrella's honest
// values, replacing the stubs #16 shipped). Queue.depth is the
// one field the dialer's session stamps per frame — it owns the
// job book the count and the idle↔busy crossing share, so a
// crossing-poked frame can never carry the pre-crossing depth
// (session.advertise). Called from the dialer's capacity
// goroutine; safe against the loops.
func (s *Supervisor) Capacity() *protocol.Capacity {
	s.mu.Lock()
	state := s.state
	models := append([]protocol.ModelSlot(nil), s.models...)
	bench := make(map[string]float64, len(s.bench))
	for k, v := range s.bench {
		bench[k] = v
	}
	device := s.device
	version := s.engineVersion
	s.mu.Unlock()

	// The probe runs outside the supervisor lock: a first measure
	// can run seconds of OS labeling commands, and the health loop
	// must not wait on it.
	//
	// The nil check is a defensive floor for a caller that bypasses
	// Run's validate (a required seam misused, not a supported
	// mode): the engine-reported device alone, zero VRAM.
	gpuReport := protocol.GPUReport{Name: device.Name, Backend: device.Backend}
	switch {
	case s.cfg.GPUOverride != nil:
		// The appliance lane (#481): the member's declared gpu is the
		// gpu object, full stop — the OS probe over the proxy box
		// never runs, so its hardware classification is never
		// advertised as the serving box's.
		gpuReport = *s.cfg.GPUOverride
	case s.cfg.GPUProbe != nil:
		gpuReport = s.cfg.GPUProbe(device)
	}
	return &protocol.Capacity{
		State: state,
		GPU:   gpuReport,
		// The advertisement's engine identity (§3, #83): family and
		// mode are the config facts, the version the engine's own
		// word (probeEngineVersion) with the config label as the
		// fallback before the first probe.
		Engine: protocol.EngineReport{
			Family:  s.identityFamily,
			Version: version,
			Mode:    s.identityMode,
		},
		Bench: bench,
		// models[].digest is the manifest digest of the exact verified
		// artifact in memory (§3) — the probe wrote it at the gate, and
		// only verified models are in the list at all (#43).
		Models: models,
		// Queue.depth is stamped by the dialer's session (see the
		// method doc); the supervisor has no queue of its own.
		Queue: protocol.QueueReport{},
	}
}

// Slots reports the node's admission capacity (#381, per endpoint
// #403): one slot count per endpoint, and each configured model's
// endpoint. The pools half maps a resolved endpoint URL to that
// endpoint's slot count — the engine's /slots answer where it
// speaks one, the configured parallel otherwise (#82) — held at
// the last known value while the endpoint stays silent. The models
// half maps model id to the endpoint URL that model's jobs resolve
// to; the dialer's session keys its admission pools by that URL, so
// ids sharing an endpoint share one budget. The mapping covers
// every configured model, verified or not: the gate answers
// capacity, never trust — the job runner owns the trust answer.
// A duplicated id answers first-wins, EngineURL's own rule —
// unreachable through Run (config validation refuses duplicates),
// the defensive floor for a caller that bypasses it.
// The count is the /slots total, never the free count the
// advertisement carries: free already subtracts the node's own
// running jobs, and a free-sized gate would settle at half capacity
// on an engine serving only guild traffic. Safe from any goroutine;
// both maps are copies.
func (s *Supervisor) Slots() (pools map[string]int, models map[string]string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	pools = make(map[string]int, len(s.epSlots))
	for k, v := range s.epSlots {
		pools[k] = v
	}
	models = make(map[string]string)
	for _, ep := range s.endpoints {
		for _, m := range ep.models {
			if _, dup := models[m.ID]; !dup {
				models[m.ID] = ep.baseURL
			}
		}
	}
	return pools, models
}

// Changes yields a token whenever the advertisement content moved —
// a state flip, a slot change, a new benchmark rate. Main forwards
// these to the dialer's out-of-band advertisement (§1.3's "and on
// change"). The channel holds one token; pending notifications
// coalesce, which is the semantics an advertisement wants.
func (s *Supervisor) Changes() <-chan struct{} { return s.changes }
