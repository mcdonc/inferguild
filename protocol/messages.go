package protocol

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Wire type names (PROTOCOL.md §§1–7). §8 reserves further names —
// model.load and model.unload read as message types; they arrive here
// as *Unknown and are ignored, which is exactly the rule.
const (
	TypeHello             = "hello"
	TypeWelcome           = "welcome"
	TypeLinkRequest       = "link.request"
	TypeLinkPending       = "link.pending"
	TypeLinkPoll          = "link.poll"
	TypeLinkGranted       = "link.granted"
	TypeCapacity          = "capacity"
	TypeCatalogUpdate     = "catalog.update"
	TypeJobStart          = "job.start"
	TypeJobReject         = "job.reject"
	TypeJobCancel         = "job.cancel"
	TypeChallengeDispatch = "challenge.dispatch"
	TypeChallengeResult   = "challenge.result"
	TypeStreamDelta       = "stream.delta"
	TypeStreamDone        = "stream.done"
	TypeStreamError       = "stream.error"
	TypeError             = "error"
)

// Node states (PROTOCOL.md §3, capacity.state). Local-first is a
// protocol-level guarantee: the beadle MUST enter paused whenever the
// member's own load needs the GPU. Unhealthy is health's guarantee:
// a beadle whose engine is broken MUST NOT advertise active — the
// guildhall must not route to it, and the connection stays up, which
// is how the guildhall tells a broken engine from a dead process.
const (
	NodeStateActive    = "active"
	NodeStatePaused    = "paused"
	NodeStateDraining  = "draining"
	NodeStateUnhealthy = "unhealthy"
)

// GPU memory models (PROTOCOL.md §3, gpu.memory_model). Discrete is a
// card with its own VRAM. Unified is a GPU without a pool of its own
// (Apple): the OS grants it a share of system memory, and the VRAM
// fields then report that allocation and its headroom, never
// whole-system free RAM. Absent means discrete; a unified node MUST
// send the field.
const (
	MemoryModelDiscrete = "discrete"
	MemoryModelUnified  = "unified"
)

// Engine modes (§3 capacity.engine.mode). Guild-built is spawn
// mode: the beadle spawned the guild's pinned llama.cpp bundle and
// hash-verified the weights (#43) — the only shape engine_build_min
// speaks about (#83). Attached is URL mode: the member's own engine,
// already running (#79); its identity is reported, not installed.
const (
	EngineModeGuildBuilt = "guild-built"
	EngineModeAttached   = "attached"
)

// Assurance levels (§3 models[].assurance) — #79's trust ladder, one
// rung per advertised model. HashVerified is the byte guarantee: the
// beadle hashed the weights against the catalog manifest (#43).
// ChallengeVerified is the engine-agnostic guarantee: the engine
// currently passes the guild's signed behavioral challenge. The
// challenge infrastructure is a later subissue and nothing mints
// this rung yet — until it lands, the hub refuses the value at
// arrival (a self-claimed rung that skips the digest gate is the
// fraud the ladder exists to close). Declared is the catalog's word
// alone: the id is cataloged and the member stands behind what
// their engine loaded — an attached model's only rung until the
// challenge infrastructure lands. Routing policy sets the floor a
// rung must meet (#84): the guildhall refuses dispatch below the
// moot's floor or the requester's, whichever is stricter — the same
// refusal shape as engine_build_min, keyed on assurance instead of
// build number.
const (
	AssuranceHashVerified      = "hash-verified"
	AssuranceChallengeVerified = "challenge-verified"
	AssuranceDeclared          = "declared"
)

// AssuranceRank orders the ladder: declared is 0, challenge-verified
// 1, hash-verified 2 — a higher rank is the stronger guarantee. An
// unknown value is −1, below every floor: the hub refuses an unknown
// rung at the wire (a value the doc never defined is never stored in
// the registry), so a rank that floors out everything is the
// defensive reading of one that slipped through anyway. The argument
// is an explicit rung — an absent field goes through
// ModelSlot.EffectiveAssurance first, which reads it as
// hash-verified; AssuranceRank("") is the floor-everything −1.
func AssuranceRank(assurance string) int {
	switch assurance {
	case AssuranceDeclared:
		return 0
	case AssuranceChallengeVerified:
		return 1
	case AssuranceHashVerified:
		return 2
	}
	return -1
}

// Challenge probe kinds (§9). A logprob probe asks the engine for a
// completion with its per-token logprobs — the OpenAI surface's
// `logprobs` field, which vLLM and llama.cpp both serve. A canary
// probe asks for a plain completion and captures only the text.
const (
	ChallengeLogprob = "logprob"
	ChallengeCanary  = "canary"
)

// Challenge set caps (§9). They bound one set's worst-case result
// frame under MaxFrameBytes — the hub's read limit — so the beadle
// can always answer within one frame, and they bound one set's
// engine load: a challenge set is a handful of fixed prompts, not a
// workload. A dispatch past a cap is a bad set: the guildhall never
// signs one, and the beadle refuses one.
const (
	MaxChallengeProbes      = 8
	MaxChallengeTokens      = 64
	MaxChallengeTopLogprobs = 5
	MaxChallengeIDLen       = 128
)

// MaxFrameBytes is the hub's default read limit (1 MiB) — an
// implementation default, not a wire law PROTOCOL.md states: the
// hub's ReadLimit is per-instance config, and a hub configured
// lower fails the connection on frames this size. The job events'
// decode cap, the dialer's advertisement budget, and the beadle's
// inbound read limit (a §9 dispatch's prompts are only frame-
// bounded) carry the same number, so the four cannot drift apart.
const MaxFrameBytes = 1 << 20

// Error codes (PROTOCOL.md §7). Session-level errors close the
// connection; job-level errors fail that job only.
const (
	CodeUnsupportedVersion = "unsupported_version"
	CodeAuthFailed         = "auth_failed"
	CodeBadMessage         = "bad_message"
	CodeModelUnavailable   = "model_unavailable"
	CodeEngineError        = "engine_error"
	CodeOverloaded         = "overloaded"
	CodeCatalogInvalid     = "catalog_invalid"
	CodeInternal           = "internal"
)

// Hello is the first frame a linked beadle sends on connect
// (PROTOCOL.md §1). A first-time node without a token uses the linking
// flow (§2) instead of sending Hello with one. daemon.engine is the
// llama.cpp build string; the guildhall routes against its build
// number (engine_build_min, §4).
type Hello struct {
	Envelope
	NodeID string       `json:"node_id"`
	Token  string       `json:"token"`
	Daemon DaemonReport `json:"daemon"`
}

// DaemonReport is the software inventory a beadle reports in hello.
type DaemonReport struct {
	Name    string `json:"name"`    // "beadle"
	Version string `json:"version"` // daemon version, stamped at build
	Engine  string `json:"engine"`  // e.g. "llama.cpp b1234"
	OS      string `json:"os"`      // e.g. "linux", "darwin"
}

// ParseEngineIdentity splits an engine identity string into its
// family and version — "llama.cpp b1234" is family llama.cpp at
// build b1234, "vllm 0.8.5" is family vllm at version 0.8.5. The
// family is the first whitespace field, the version everything
// after it; an empty or blank identity splits to ("", "").
func ParseEngineIdentity(identity string) (family, version string) {
	family, rest, _ := strings.Cut(strings.TrimSpace(identity), " ")
	return family, strings.TrimSpace(rest)
}

// ParseEngineBuild extracts the build number from the engine identity
// string hello.daemon.engine carries ("llama.cpp b1234", "mock-engine
// b0") — the number engine_build_min floors against (§4; ENGINES.md:
// the build number is engine_build_min). The build is a reported
// config fact, not something measured at runtime; an identity without
// one reads as build 0, which floors out every model with a positive
// floor — fail-closed, the same direction as every other refusal in
// the protocol.
func ParseEngineBuild(identity string) int {
	// The build token is "b" + digits as a whole field — the first
	// such field wins. A sign survives Atoi ("b+12" reads as 12) and
	// a capital B is not a token ("B1234" reads as no build); the
	// identities real engines carry never use either.
	for _, field := range strings.Fields(identity) {
		if len(field) < 2 || field[0] != 'b' {
			continue
		}
		n, err := strconv.Atoi(field[1:])
		if err == nil && n >= 0 {
			return n
		}
	}
	return 0
}

// Welcome is the guildhall's reply to an accepted hello (§1).
type Welcome struct {
	Envelope
	HeartbeatS     int       `json:"heartbeat_s"`
	CatalogVersion int       `json:"catalog_version"`
	ServerTime     time.Time `json:"server_time"`
}

// LinkRequest opens the device-flow linking (§2): a node that has never
// been linked, or whose token was revoked, asks for human approval.
// The doc leaves its payload unspecified — the connection itself is
// the linking session; link.pending carries the human-facing code.
type LinkRequest struct {
	Envelope
}

// LinkPending is the guildhall's reply to link.request (§2): the code
// and URL the beadle displays for a signed-in member to approve.
type LinkPending struct {
	Envelope
	Code string `json:"code"`
	URL  string `json:"url"`
}

// LinkPoll asks the guildhall whether the pending link was approved
// (§2). Payload unspecified in the doc, like link.request: the
// connection scopes the poll to the link it opened.
type LinkPoll struct {
	Envelope
}

// LinkGranted is the reply once a member approves the link (§2): the
// node's identity and token. From then on the node authenticates with
// hello.
type LinkGranted struct {
	Envelope
	NodeID string `json:"node_id"`
	Token  string `json:"token"`
}

// Capacity is the beadle's advertisement, sent every heartbeat_s and
// immediately on change (§3). Routing decisions are made from this
// message alone.
type Capacity struct {
	Envelope
	State  string             `json:"state"` // NodeStateActive | NodeStatePaused | NodeStateDraining | NodeStateUnhealthy
	GPU    GPUReport          `json:"gpu"`
	Engine EngineReport       `json:"engine"`
	Bench  map[string]float64 `json:"bench"` // "<model>_tok_s" → measured self-benchmark
	Models []ModelSlot        `json:"models"`
	Queue  QueueReport        `json:"queue"`
	Tiers  []string           `json:"tiers"`
}

// EngineReport is the advertisement's engine identity (§3): what
// family of engine serves this node, the version it reports about
// itself, and the serving mode (#83). Guild-built mode carries the
// pinned bundle's config fact ("llama.cpp" at "b1234"); attached
// mode reports the member's engine — the family is the declared
// config label, the version the engine's own answer to /version
// where it offers one, the config's word where it does not. A frame
// without the engine object (a beadle that predates the field, per
// the N−1 rule) decodes to the zero EngineReport, whose EffectiveMode
// reads as guild-built: every beadle before attach mode was one.
type EngineReport struct {
	Family  string `json:"family,omitempty"`  // e.g. "llama.cpp", "vllm", "radiance"
	Version string `json:"version,omitempty"` // e.g. "b1234", "0.8.5"
	Mode    string `json:"mode,omitempty"`    // EngineModeGuildBuilt | EngineModeAttached
}

// EffectiveMode returns the mode a consumer should assume: the
// wire's absent (the zero value after decode — a beadle that predates
// the field, per the N−1 rule) reads as guild-built. Compare against
// this, never against Mode == EngineModeGuildBuilt, which
// misclassifies absent frames — the same shape as GPUReport's
// EffectiveMemoryModel.
func (e EngineReport) EffectiveMode() string {
	if e.Mode == "" {
		return EngineModeGuildBuilt
	}
	return e.Mode
}

// GPUReport is measured, vendor-neutral capability (§3): what the node
// is, not what its nameplate says. MemoryModel says what the VRAM
// fields mean — see the MemoryModel* constants. An unset MemoryModel
// omits the field (the wire's absent); EffectiveMemoryModel reads
// that as discrete.
type GPUReport struct {
	Name        string `json:"name"`
	Backend     string `json:"backend"`                // cpu | vulkan | cuda12 | metal | rocm
	MemoryModel string `json:"memory_model,omitempty"` // MemoryModelDiscrete | MemoryModelUnified; absent = discrete
	VRAMTotalMB int    `json:"vram_total_mb"`
	VRAMFreeMB  int    `json:"vram_free_mb"`
}

// EffectiveMemoryModel returns the memory model a consumer should
// assume: the wire's absent (the zero value after decode — a beadle
// that predates the field, per the N−1 rule) reads as discrete.
// Compare against this, never against MemoryModel ==
// MemoryModelDiscrete, which misclassifies absent frames.
func (g GPUReport) EffectiveMemoryModel() string {
	if g.MemoryModel == "" {
		return MemoryModelDiscrete
	}
	return g.MemoryModel
}

// ModelSlot is one loaded model in a capacity advertisement. Digest
// is the manifest digest of the exact verified artifact in memory —
// carried where the rung claims bytes were hashed (hash-verified,
// #43), absent where it does not (declared: the engine holds the
// weights, nothing was hashed). A model missing from the signed
// catalog invalidates the whole advertisement. Assurance is the
// trust ladder's rung the model claims (#79, §3's models[].assurance):
// hash-verified, challenge-verified, or declared — absent reads as
// hash-verified, see EffectiveAssurance. SlotsFree is
// concurrent-session headroom (KV-cache proxy) — the real-time
// admission signal. Slots are engine-level concurrency, never
// per-model: every model one engine serves advertises the same
// count (#82).
type ModelSlot struct {
	ID        string `json:"id"`
	Digest    string `json:"digest"`
	Assurance string `json:"assurance,omitempty"`
	SlotsFree int    `json:"slots_free"`
}

// EffectiveAssurance returns the assurance level a consumer should
// assume: the wire's absent (the zero value after decode — a beadle
// that predates the field, per the N−1 rule) reads as hash-verified.
// Every beadle before the field was guild-built, and a guild-built
// model is hash-verified or not advertised at all (#43). Compare
// against this, never against Assurance == AssuranceHashVerified,
// which misclassifies absent frames — the same shape as
// EngineReport's EffectiveMode and GPUReport's EffectiveMemoryModel.
func (ms ModelSlot) EffectiveAssurance() string {
	if ms.Assurance == "" {
		return AssuranceHashVerified
	}
	return ms.Assurance
}

// QueueReport is the node's own queue depth.
type QueueReport struct {
	Depth int `json:"depth"`
}

// CatalogUpdate is the guildhall's full Book-of-Rates snapshot, sent
// on connect and on every change (§4 — catalogs are small). The
// beadle MUST verify the signature and every file hash before loading
// (verification itself is a later subissue; here signature is an
// opaque string, e.g. "ed25519:...").
type CatalogUpdate struct {
	Envelope
	CatalogVersion int     `json:"catalog_version"`
	Signature      string  `json:"signature"`
	Catalog        Catalog `json:"catalog"`
}

// Catalog is the signed model list.
type Catalog struct {
	Models []ModelEntry `json:"models"`
}

// Container formats an ArtifactSet may name (§4). GGUF is the
// single-file container llama.cpp loads. Rad is the Radiance
// swap-on-demand engine's container — also one file per model.
// Safetensors is vLLM's weights format: an index plus the shards it
// names, hashed as one set because the engine loads them as one
// set (#89 — the attached-node containers the ladder's hash rung
// can reach).
const (
	ContainerGGUF        = "gguf"
	ContainerRad         = "rad"
	ContainerSafetensors = "safetensors"
)

// ModelEntry is one catalog model. TierMin is a performance class
// (VRAM band + expected tok/s band), not a vendor name.
// EngineBuildMin is the llama.cpp build that first supports this
// architecture and quant; see §4 for both compatibility rules.
// Artifacts carries the attached-node containers (#89): the same
// model identity as Files, in the formats the members' own engines
// load — an entry is identity-level, one id naming every container
// the guild stands behind for that model. Absent on an entry that
// blesses the guild-built container only.
type ModelEntry struct {
	ID             string         `json:"id"`
	Quant          string         `json:"quant"`
	Context        int            `json:"context"`
	Price          Price          `json:"price"`
	TierMin        string         `json:"tier_min"`
	EngineBuildMin int            `json:"engine_build_min"`
	Files          []ModelFile    `json:"files"`
	Artifacts      []ArtifactSet  `json:"artifacts,omitempty"`
	Rates          *EntryRates    `json:"rates,omitempty"`
	Challenge      *ChallengeSpec `json:"challenge,omitempty"`
}

// EntryRates is the per-rung pricing (#92): what a slot bills at
// when its assurance rung is the named one. The entry's base Price
// is the declared rung's rate; an override here serves a stronger
// rung — the challenge-verified capture earned the guild's verdict,
// the hash-verified bytes carried the manifest's digest, and the
// guild may price the stronger guarantee differently. An absent
// override serves the base Price, so a founder prices per rung
// only where the guild's policy says the rung is worth a different
// number. Published to nodes and clients with the rest of the
// entry — pricing is the public contract.
type EntryRates struct {
	Challenge *Price `json:"challenge,omitempty"`
	Hash      *Price `json:"hash,omitempty"`
}

// Override returns the rung's rate override: the price the entry
// carries for the named assurance rung, ok false when it carries
// none — the base Price serves that rung. Declared never
// overrides: the base price is declared's rate. One lookup for
// every reader of the per-rung pricing (#92).
func (r *EntryRates) Override(rung string) (Price, bool) {
	if r == nil {
		return Price{}, false
	}
	switch rung {
	case AssuranceChallengeVerified:
		if r.Challenge != nil {
			return *r.Challenge, true
		}
	case AssuranceHashVerified:
		if r.Hash != nil {
			return *r.Hash, true
		}
	}
	return Price{}, false
}

// ChallengeSpec is the challenge rung's behavioral reference (#92):
// what the true model answers, per probe id of the guild's signed
// probe file (#90), judged within the tolerance band its quant
// class pins (catalog.BandOf). A canary reference names the
// expected completion text; a logprob reference names one logprob
// per generated token, in generation order — the values compare
// positionally, because token spellings drift across engines
// (llama.cpp and vLLM detokenize differently) while the logprob
// profile is the model's own voice.
//
// This is guildhall-side material: the guildhall's publish path
// strips it from the signed catalog, because a node holding the
// answers could special-case the probes — and a proxy that knows
// the expected capture wins the ladder's game without ever
// running the model. What ships is the probes (#90's dispatch) and
// the verdict; what never ships is the answer key.
type ChallengeSpec struct {
	References []ChallengeReference `json:"references"`
}

// ChallengeReference is one probe's answer key: the probe id it
// belongs to, and exactly one evidence kind — the canary's
// expected text, or the logprob profile's expected values.
type ChallengeReference struct {
	Probe    string    `json:"probe"`
	Canary   string    `json:"canary,omitempty"`
	Logprobs []float64 `json:"logprobs,omitempty"`
}

// ArtifactSet is one attached-node container's manifest (#89): the
// format, and the content-addressed files that make the artifact up
// — one container file for gguf and rad, the index plus its shards
// for safetensors. The set is the hash rung's contract for an
// attached engine: a member declares which container their engine
// loads and where it lies on disk, and the beadle hashes the set in
// place against these lines. Set files carry no URL obligation —
// the beadle never fetches an attached set (the engine already
// holds the weights, and fetched bytes would vouch for weights the
// engine never loaded); the canonical source is the member's
// declaration, not the guild's transport.
type ArtifactSet struct {
	Format string      `json:"format"`
	Files  []ModelFile `json:"files"`
}

// Price is the manifest's price in integer groats per thousand
// tokens — the ledger's unit, one grot being the smallest move a
// balance can make — in and out halves (the in half prices the
// prompt, the out half the completion). §4's original example
// carried fractional numbers that predate the groats; the integers
// are the reconciliation, the field names unchanged.
type Price struct {
	InPer1k  int64 `json:"in_per_1k"`
	OutPer1k int64 `json:"out_per_1k"`
}

// ModelFile is one weights shard, content-addressed.
type ModelFile struct {
	Name   string `json:"name"`
	SHA256 string `json:"sha256"`
	Bytes  int64  `json:"bytes"`
	URL    string `json:"url"`
}

// JobStart routes one client request to a node (§5). Request is the
// client's OpenAI chat-completions body; the gateway resolved its
// model to a catalog ID before dispatch (there is deliberately no
// model field inside ChatRequest).
type JobStart struct {
	Envelope
	Job     string      `json:"job"`
	Model   string      `json:"model"`
	Tier    string      `json:"tier"`
	Request ChatRequest `json:"request"`
}

// ChatRequest is the OpenAI chat-completions body the beadle maps onto
// the local engine (§5). The doc says request IS the client's body —
// so fields this package does not interpret are preserved on decode
// and re-emitted on encode, at the top level and inside messages[]
// (custom JSON below): "receivers MUST ignore unknown fields" must not
// become "relays drop them". The known sampling parameters are
// pointers so an absent field stays absent — fabricating
// temperature=0 on relay would change engine behavior. The gateway
// resolved the body's model to a catalog ID before dispatch, so there
// is deliberately no model field here.
//
// Known keys are matched case-insensitively (encoding/json's folding
// rule) and re-emitted in canonical lowercase: a client that sent
// "Temperature" gets a normalized key, never a duplicate. Edge
// normalizations of invalid shapes, documented here so the comments
// match behavior at every level: an empty messages list is not a
// valid request and relays as absent (so a "messages":[] body is not
// round-trip-identical); "request":null and messages:[null] relay
// as {} and [{}]; role:"" relays as absent; content:null is preserved
// verbatim.
type ChatRequest struct {
	Messages    []ChatMessage `json:"messages,omitempty"`
	Temperature *float64      `json:"temperature,omitempty"`
	MaxTokens   *int          `json:"max_tokens,omitempty"`
	Stream      *bool         `json:"stream,omitempty"`

	// unknown holds every other field of the client's body, verbatim,
	// so Marshal can re-emit it. Relayed, never interpreted.
	unknown map[string]json.RawMessage `json:"-"`
}

// knownRequestFields is the set ChatRequest interprets itself (keys
// matched case-insensitively); everything else in the body lands in
// unknown.
var knownRequestFields = map[string]bool{
	"messages": true, "temperature": true, "max_tokens": true, "stream": true,
}

// UnmarshalJSON decodes the known fields and captures the rest.
func (r *ChatRequest) UnmarshalJSON(b []byte) error {
	type plain ChatRequest // no methods: no recursion
	var p plain
	if err := json.Unmarshal(b, &p); err != nil {
		return err
	}
	*r = ChatRequest(p)
	unknown, err := splitUnknown(b, knownRequestFields)
	if err != nil {
		return err
	}
	r.unknown = unknown
	return nil
}

// MarshalJSON emits the known fields plus the preserved unknown ones.
func (r ChatRequest) MarshalJSON() ([]byte, error) {
	type plain ChatRequest
	b, err := json.Marshal(plain(r))
	if err != nil {
		return nil, err
	}
	return mergeUnknown(b, r.unknown)
}

// ChatMessage is one entry of the request's message list. Content is
// raw JSON: text in phase 0, multimodal arrays pass through for the
// engine mapping to handle. Uninterpreted fields — tool_calls, name,
// tool_call_id, … — are preserved and re-emitted like ChatRequest's.
type ChatMessage struct {
	Role    string          `json:"role,omitempty"`
	Content json.RawMessage `json:"content,omitempty"`

	unknown map[string]json.RawMessage `json:"-"`
}

var knownMessageFields = map[string]bool{"role": true, "content": true}

// UnmarshalJSON decodes the known fields and captures the rest.
func (m *ChatMessage) UnmarshalJSON(b []byte) error {
	type plain ChatMessage
	var p plain
	if err := json.Unmarshal(b, &p); err != nil {
		return err
	}
	*m = ChatMessage(p)
	unknown, err := splitUnknown(b, knownMessageFields)
	if err != nil {
		return err
	}
	m.unknown = unknown
	return nil
}

// MarshalJSON emits the known fields plus the preserved unknown ones.
func (m ChatMessage) MarshalJSON() ([]byte, error) {
	type plain ChatMessage
	b, err := json.Marshal(plain(m))
	if err != nil {
		return nil, err
	}
	return mergeUnknown(b, m.unknown)
}

// splitUnknown returns every field of the JSON object b that does
// not match a known field, verbatim. Matching uses strings.EqualFold
// — encoding/json's own case-insensitive folding rule — so a key
// that fills a known field never survives into the unknown set and
// cannot duplicate on re-encode.
func splitUnknown(b []byte, known map[string]bool) (map[string]json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(b, &fields); err != nil {
		return nil, err
	}
	for name := range fields {
		if matchesKnown(name, known) {
			delete(fields, name)
		}
	}
	if len(fields) == 0 {
		return nil, nil // absent and empty must compare equal
	}
	return fields, nil
}

// matchesKnown reports whether name folds onto any known field name.
func matchesKnown(name string, known map[string]bool) bool {
	for k := range known {
		if strings.EqualFold(name, k) {
			return true
		}
	}
	return false
}

// mergeUnknown re-emits the fields captured by splitUnknown
// alongside the encoded known ones.
func mergeUnknown(b []byte, unknown map[string]json.RawMessage) ([]byte, error) {
	if len(unknown) == 0 {
		return b, nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(b, &fields); err != nil {
		return nil, err
	}
	for name, v := range unknown {
		fields[name] = v
	}
	return json.Marshal(fields)
}

// JobReject declines a job.start (§5): a race with the node's own
// capacity. Job identifies the rejected request — every other
// job-scoped message carries it, and the gateway needs it to reroute.
// (Doc amendment, review finding: the original example omitted it,
// leaving reject correlation to an unstated mid-echo convention.)
type JobReject struct {
	Envelope
	Job    string `json:"job"`
	Reason string `json:"reason"` // e.g. CodeOverloaded
}

// JobCancel tells the beadle the client went away (§5). The beadle
// aborts the engine request and emits nothing further for that job.
type JobCancel struct {
	Envelope
	Job string `json:"job"`
}

// ChallengeDispatch is the guildhall's behavioral probe set for one
// advertised model (§9, #91): the logprob captures and canary
// completions the ladder's challenge rung is built from. Challenge
// is the set's rotation identity; the guildhall accepts results for
// the set it currently has out, so a replayed answer lands nowhere.
// Signature is the guild key's signature over the set's canonical
// form — catalog.update's trust root and shape, and the beadle
// refuses an unsigned or foreign-signed set the way it refuses an
// unsigned catalog.
type ChallengeDispatch struct {
	Envelope
	Challenge string           `json:"challenge"`
	Model     string           `json:"model"`
	Signature string           `json:"signature"`
	Probes    []ChallengeProbe `json:"probes"`
}

// ChallengeProbe is one fixed request in a challenge set. The probe
// body is OpenAI-shaped on purpose: messages are what a client would
// send, and the engine mapping is the job path's own. MaxTokens
// bounds the generation; Temperature pins the sampling (challenge
// sets pin 0, where generation is most deterministic). A logprob
// probe names TopLogprobs — the alternatives captured per token; a
// canary probe leaves it absent.
type ChallengeProbe struct {
	ID          string        `json:"id"`
	Kind        string        `json:"kind"` // ChallengeLogprob | ChallengeCanary
	Messages    []ChatMessage `json:"messages"`
	MaxTokens   int           `json:"max_tokens"`
	Temperature *float64      `json:"temperature,omitempty"`
	TopLogprobs int           `json:"top_logprobs,omitempty"`
}

// ChallengeResult is the beadle's capture for one challenge set
// (§9), one frame per dispatch: per probe, either the logprob
// capture (each generated token with its logprob and the requested
// alternatives) or the canary text, plus the honest failure where a
// probe could not run. The guildhall verifies against the catalog's
// reference profiles and per-quant tolerance bands (#92) and mints
// the verdict; the capture itself claims nothing.
type ChallengeResult struct {
	Envelope
	Challenge string        `json:"challenge"`
	Model     string        `json:"model"`
	Probes    []ProbeResult `json:"probes"`
}

// ProbeResult is one probe's outcome. Error non-empty means the
// probe failed honestly (the engine refused or died mid-probe); the
// other fields carry what came back when it did not. FinishReason
// and UsageReport are the completion's own, the same shapes §5's
// stream events use; Text is the canary's completion; Logprobs is
// the capture, in generation order.
type ProbeResult struct {
	Probe        string         `json:"probe"`
	FinishReason string         `json:"finish_reason,omitempty"`
	Text         string         `json:"text,omitempty"`
	Logprobs     []TokenLogprob `json:"logprobs,omitempty"`
	UsageReport  UsageReport    `json:"usage_report"`
	Error        string         `json:"error,omitempty"`
}

// TokenLogprob is one generated token of a logprob capture: the
// token text, its logprob, and the top alternatives the probe asked
// for — the profile the guildhall compares against the catalog's
// reference (within the per-quant tolerance bands, #92).
type TokenLogprob struct {
	Token   string       `json:"token"`
	Logprob float64      `json:"logprob"`
	Top     []TopLogprob `json:"top,omitempty"`
}

// TopLogprob is one alternative in a token's top-logprobs list.
type TopLogprob struct {
	Token   string  `json:"token"`
	Logprob float64 `json:"logprob"`
}

// ValidateChallenge checks a dispatch's shape at the wire: the set
// and model are named, the probes fit §9's caps, each names a known
// kind with at least one message and a sane sampling request, and a
// logprob probe asks for alternatives inside the cap. Both ends run
// it — the guildhall before it signs, the beadle on arrival — so a
// set past the caps is refused before it costs a generation.
func ValidateChallenge(d *ChallengeDispatch) error {
	if d.Challenge == "" {
		return fmt.Errorf("challenge: empty set id")
	}
	if len(d.Challenge) > MaxChallengeIDLen {
		return fmt.Errorf("challenge: set id is %d bytes — the cap is %d", len(d.Challenge), MaxChallengeIDLen)
	}
	if d.Model == "" {
		return fmt.Errorf("challenge %s: empty model", d.Challenge)
	}
	if len(d.Model) > MaxChallengeIDLen {
		return fmt.Errorf("challenge %s: model id is %d bytes — the cap is %d", d.Challenge, len(d.Model), MaxChallengeIDLen)
	}
	if len(d.Probes) == 0 {
		return fmt.Errorf("challenge %s: no probes — a set with nothing to answer verifies nothing", d.Challenge)
	}
	if len(d.Probes) > MaxChallengeProbes {
		return fmt.Errorf("challenge %s: %d probes — the cap is %d, and a set past it cannot answer inside one frame", d.Challenge, len(d.Probes), MaxChallengeProbes)
	}
	ids := make(map[string]bool, len(d.Probes))
	for i := range d.Probes {
		if err := validateChallengeProbe(d.Challenge, i, &d.Probes[i], ids); err != nil {
			return err
		}
	}
	return nil
}

// validateChallengeProbe checks one probe of a set: a unique id, a
// known kind, a prompt to send, and sampling inside the caps — the
// per-kind rules live at the end, where the kinds differ.
func validateChallengeProbe(challenge string, i int, p *ChallengeProbe, ids map[string]bool) error {
	if p.ID == "" {
		return fmt.Errorf("challenge %s: probe %d has an empty id", challenge, i)
	}
	if len(p.ID) > MaxChallengeIDLen {
		return fmt.Errorf("challenge %s: probe %d id is %d bytes — the cap is %d", challenge, i, len(p.ID), MaxChallengeIDLen)
	}
	if ids[p.ID] {
		return fmt.Errorf("challenge %s: probe %q appears twice — result correlation reads the ids", challenge, p.ID)
	}
	ids[p.ID] = true
	switch p.Kind {
	case ChallengeLogprob, ChallengeCanary:
	default:
		return fmt.Errorf("challenge %s: probe %q is %q — the kinds are logprob and canary", challenge, p.ID, p.Kind)
	}
	if len(p.Messages) == 0 {
		return fmt.Errorf("challenge %s: probe %q has no messages — a probe with no prompt generates nothing", challenge, p.ID)
	}
	if p.MaxTokens < 1 || p.MaxTokens > MaxChallengeTokens {
		return fmt.Errorf("challenge %s: probe %q asks for %d tokens — the cap is %d", challenge, p.ID, p.MaxTokens, MaxChallengeTokens)
	}
	if p.Temperature != nil && (*p.Temperature < 0 || *p.Temperature > 2) {
		return fmt.Errorf("challenge %s: probe %q pins temperature %v — outside OpenAI's range", challenge, p.ID, *p.Temperature)
	}
	return validateProbeKind(challenge, p)
}

// validateProbeKind holds the one rule the kinds disagree on: a
// logprob probe names its alternatives, a canary carries none.
func validateProbeKind(challenge string, p *ChallengeProbe) error {
	switch p.Kind {
	case ChallengeLogprob:
		if p.TopLogprobs < 1 || p.TopLogprobs > MaxChallengeTopLogprobs {
			return fmt.Errorf("challenge %s: probe %q asks for %d alternatives — the cap is %d", challenge, p.ID, p.TopLogprobs, MaxChallengeTopLogprobs)
		}
	case ChallengeCanary:
		if p.TopLogprobs != 0 {
			return fmt.Errorf("challenge %s: probe %q is a canary and carries top_logprobs — a canary captures text, not logprobs", challenge, p.ID)
		}
	}
	return nil
}

// StreamDelta is one normalized output event (§5) — the beadle does
// not relay SSE bytes. Exactly one of Text, Reasoning, ToolCall is
// set per the doc's examples; the fields coexist so a future delta
// may carry more than one. ToolCall is raw JSON: the doc leaves its
// shape unspecified ("{…}").
type StreamDelta struct {
	Envelope
	Job       string          `json:"job"`
	Text      string          `json:"text,omitempty"`
	Reasoning string          `json:"reasoning,omitempty"`
	ToolCall  json.RawMessage `json:"tool_call,omitempty"`
}

// StreamDone terminates a successful stream (§5). UsageReport is the
// node's own count — informational only; the gateway counts tokens
// itself and is the metering authority.
type StreamDone struct {
	Envelope
	Job          string      `json:"job"`
	FinishReason string      `json:"finish_reason"` // e.g. "stop"
	UsageReport  UsageReport `json:"usage_report"`
}

// UsageReport is the node's own token count, for audit only.
type UsageReport struct {
	PromptTokens int `json:"prompt_tokens"`
	OutputTokens int `json:"output_tokens"`
}

// StreamError fails one job (§5) — a job-level error; the session
// stays open.
type StreamError struct {
	Envelope
	Job     string `json:"job"`
	Code    string `json:"code"` // a §7 code
	Message string `json:"message"`
}

// Error is a typed protocol error, either direction (§7). A
// session-level error closes the connection; a job-level error fails
// that job only.
type Error struct {
	Envelope
	Code    string `json:"code"` // a Code* constant
	Message string `json:"message,omitempty"`
}

// messageTypes maps wire type names to fresh message values — the
// Decode registry. Every v1 type is here; unregistered names decode
// to Unknown and are ignored (forward compatibility).
var messageTypes = map[string]func() Message{
	TypeHello:             func() Message { return &Hello{} },
	TypeWelcome:           func() Message { return &Welcome{} },
	TypeLinkRequest:       func() Message { return &LinkRequest{} },
	TypeLinkPending:       func() Message { return &LinkPending{} },
	TypeLinkPoll:          func() Message { return &LinkPoll{} },
	TypeLinkGranted:       func() Message { return &LinkGranted{} },
	TypeCapacity:          func() Message { return &Capacity{} },
	TypeCatalogUpdate:     func() Message { return &CatalogUpdate{} },
	TypeJobStart:          func() Message { return &JobStart{} },
	TypeJobReject:         func() Message { return &JobReject{} },
	TypeJobCancel:         func() Message { return &JobCancel{} },
	TypeChallengeDispatch: func() Message { return &ChallengeDispatch{} },
	TypeChallengeResult:   func() Message { return &ChallengeResult{} },
	TypeStreamDelta:       func() Message { return &StreamDelta{} },
	TypeStreamDone:        func() Message { return &StreamDone{} },
	TypeStreamError:       func() Message { return &StreamError{} },
	TypeError:             func() Message { return &Error{} },
}
