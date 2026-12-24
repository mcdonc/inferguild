package main

// The guild-status end to end (issue #55): a real guildhall side —
// hub, relay, ledger, identity, member tokens, both account routes —
// against a real daemon side — supervisor, dialer, mock engine, the
// daemon's control socket — with the CLI's two halves run in
// process. The acceptance pins live here: the report's numbers are
// the journal's numbers, a member below its floor sees numbers not
// an error, and the serving state the CLI prints is the capacity
// advertisement the guildhall holds.

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/guild/internal/creds"
	"github.com/mcdonc/inferguild/guild/internal/ctl"
	"github.com/mcdonc/inferguild/guild/internal/dial"
	"github.com/mcdonc/inferguild/guild/internal/engine"
	"github.com/mcdonc/inferguild/guild/internal/gpu"
	"github.com/mcdonc/inferguild/guild/internal/jobs"
	"github.com/mcdonc/inferguild/guild/internal/pause"
	"github.com/mcdonc/inferguild/internal/account"
	"github.com/mcdonc/inferguild/internal/apikey"
	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/identity"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/membertoken"
	"github.com/mcdonc/inferguild/internal/mockengine"
	"github.com/mcdonc/inferguild/internal/relay"
	"github.com/mcdonc/inferguild/protocol"
)

const (
	stNodeID  = "n_st"
	stToken   = "ntok_st"
	stSpender = "cli"  // the member whose key spends
	stEarner  = "node" // the member the node is bound to — the credit leg
	stModel   = "mock-8b-q4"
)

// statusStack is the whole spike in process, with the account
// routes mounted and the daemon's control socket listening.
type statusStack struct {
	hub       *hub.Hub
	led       *ledger.Store
	d         *dial.Dialer
	state     string // the node's state dir (socket + node.json)
	sock      string // the control socket's path
	srv       *httptest.Server
	tokKey    string // the spender's API key (plaintext, printed once)
	earnerKey string // the node member's own key — the page test's identity
	stop      func()
}

// startStatusStack wires the stack and waits for the node to be
// active — the same gate the e2e lane uses, because a node that has
// not advertised cannot have a serving state to report.
func startStatusStack(t *testing.T) *statusStack {
	t.Helper()
	log := slog.New(slog.DiscardHandler)

	stateDir := t.TempDir()
	if err := creds.SaveNew(
		filepath.Join(stateDir, "node.json"), stNodeID, stToken,
	); err != nil {
		t.Fatalf("seed node identity: %v", err)
	}

	cl := newCatalogLoop(t, stModel)
	led, err := ledger.Open(filepath.Join(t.TempDir(), "ledger.db"))
	if err != nil {
		t.Fatalf("ledger: %v", err)
	}
	t.Cleanup(func() { _ = led.Close() })

	idm := identity.NewMap(map[string]string{stNodeID: stToken})
	if err := idm.Bind(stNodeID, stEarner); err != nil {
		t.Fatalf("bind: %v", err)
	}
	// Two credential kinds, two files (#133): the API keys
	// authenticate the OpenAI surface's chats, the member token
	// authenticates the member API's tab — the account root's own
	// surface (#158 retracted the page).
	toks, err := apikey.CreateFile(
		filepath.Join(t.TempDir(), "api-tokens.json"),
	)
	if err != nil {
		t.Fatalf("tokens: %v", err)
	}
	spenderTok, err := toks.Issue(stSpender, "spender-app")
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	keys, err := membertoken.CreateFile(filepath.Join(t.TempDir(), "keys.json"))
	if err != nil {
		t.Fatalf("keys: %v", err)
	}
	earnerKey, err := keys.Issue(stEarner)
	if err != nil {
		t.Fatalf("issue earner: %v", err)
	}

	h := hub.New(hub.Config{Store: idm, Catalog: cl.Hub})
	// The relay's identify seam (#133's shape): the API key
	// names the spender, and a first request ensures the account
	// before any entry can carry the name.
	identify := func(req *http.Request) (string, string, bool) {
		tok, ok := membertoken.Bearer(req)
		if !ok {
			return "", "", false
		}
		member, label, ok := toks.Lookup(tok)
		if !ok {
			return "", "", false
		}
		if err := led.EnsureMember(member); err != nil {
			t.Errorf("ensure %s: %v", member, err)
		}
		return member, label, true
	}
	billing := &relay.Billing{
		RateDefault:  1,
		FloorDefault: -100,
		MaxTokens:    2048,
	}
	billing.Catalog = cl.Rates
	r := relay.New(relay.Config{Hub: h, Ledger: led, Identity: idm,
		Billing: billing, Identify: identify, Log: log})

	acct := &account.Surface{
		Nodes:        idm,
		Ledger:       led,
		Hub:          h,
		FloorDefault: -100,
	}
	mux := http.NewServeMux()
	mux.Handle("/node", h.Handler())
	mux.Handle("/v1/chat/completions", r.Handler())
	mux.Handle("GET /account/status", acct.StatusHandler())
	srv := httptest.NewServer(mux)

	// 5ms per token ≈ 200 tok/s: honestly inside the t1 band the
	// catalog prices the model at, so the plausibility check credits
	// the job instead of voiding it — the earnings number must be a
	// credit, not a burn.
	eng, err := mockengine.New(mockengine.Config{
		Models:     []mockengine.Model{{ID: stModel, Parallel: 2}},
		TokenDelay: 5 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("mockengine: %v", err)
	}
	engSrv := httptest.NewServer(eng.Handler())

	auth := pause.New(log)
	sup := engine.New(engine.Config{
		Identity: e2eIdentity,
		URL:      engSrv.URL,
		Models: []engine.ModelSpec{
			{ID: stModel},
		},
		GPUProbe:       gpu.OS,
		Verifier:       cl.Store,
		HealthInterval: 10 * time.Millisecond,
		BenchInterval:  time.Hour,
		Log:            log,
	})
	runner := jobs.New(jobs.Config{Resolve: sup.EngineURL, Log: log})
	fileCreds, ferr := creds.Open(filepath.Join(stateDir, "node.json"))
	if ferr != nil {
		t.Fatalf("open node identity: %v", ferr)
	}
	d := dial.New(dial.Config{
		URL:         srv.URL + "/node",
		Credentials: fileCreds,
		Daemon:      daemonReport(e2eIdentity),
		Capacity:    sup.Capacity,
		Jobs:        runner.Run,
		Catalog:     cl.Store.SetCatalog,
		Paused:      auth.Paused,
		MinBackoff:  5 * time.Millisecond,
		MaxBackoff:  20 * time.Millisecond,
		Jitter:      func(d time.Duration) time.Duration { return d },
		Heartbeat:   25 * time.Millisecond,
		Log:         log,
	})
	go func() {
		for range sup.Changes() {
			d.Notify()
		}
	}()

	sockSrv := startControl(stateDir, auth, d, log)
	if sockSrv == nil {
		t.Fatal("control socket did not start")
	}

	ctx, cancel := context.WithCancel(context.Background())
	dialDone := make(chan error, 1)
	engDone := make(chan error, 1)
	go func() { dialDone <- d.Run(ctx) }()
	go func() { engDone <- sup.Run(ctx) }()
	var stopOnce sync.Once
	stop := func() {
		stopOnce.Do(func() {
			cancel()
			_ = sockSrv.Close()
			for _, ch := range []<-chan error{dialDone, engDone} {
				select {
				case <-ch:
				case <-time.After(2 * time.Second):
					t.Errorf("component did not stop")
				}
			}
		})
	}
	t.Cleanup(stop)
	t.Cleanup(srv.Close)
	t.Cleanup(engSrv.Close)
	t.Cleanup(h.Close)

	s := &statusStack{
		hub: h, led: led, d: d, state: stateDir,
		sock: sockSrv.Path(), srv: srv,
		tokKey: spenderTok, earnerKey: earnerKey, stop: stop}

	// The node is active: the registry holds a real advertisement.
	statusPoll(t, "node active in the registry", 5*time.Second, func() bool {
		n, ok := h.Get(stNodeID)
		return ok && n.Connected && n.State == protocol.NodeStateActive
	})
	return s
}

// statusPoll waits for cond to hold, failing the test on deadline.
func statusPoll(
	t *testing.T,
	what string,
	deadline time.Duration,
	cond func() bool,
) {
	t.Helper()
	end := time.Now().Add(deadline)
	for time.Now().Before(end) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Errorf("timed out waiting for %s", what)
}

// runStatusCapture runs the CLI with the report captured; the exit
// code and the report come back for the assertions.
func runStatusCapture(t *testing.T, args []string) (int, string) {
	code, report, _ := runStatusCaptureErr(t, args)
	return code, report
}

// runStatusCaptureErr also captures stderr — the ledger half's
// skip and refusal notes go there, not to the report. The CLI runs
// through the real command tree (issue #290); the report's writer
// is swapped so the assertions read it apart from the stream.
func runStatusCaptureErr(
	t *testing.T, args []string,
) (int, string, string) {
	var buf bytes.Buffer
	old := statusOut
	statusOut = &buf
	root := newRootCmd()
	root.SetArgs(append([]string{"status"}, args...))
	code, _, errOut := execRoot(t, root)
	statusOut = old
	return code, buf.String(), errOut
}

// postChat spends one metered request: the spender's key on the
// OpenAI surface, the model routed to the stack's node.
func (s *statusStack) postChat(t *testing.T) {
	t.Helper()
	req, err := http.NewRequest(
		http.MethodPost,
		s.srv.URL+"/v1/chat/completions",
		strings.NewReader(
			fmt.Sprintf(
				`{"model":%q,"messages":[{"role":"user","content":"hello guild"}]}`,
				stModel,
			),
		),
	)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+s.tokKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("chat status %d, want 200:\n%s", resp.StatusCode, body)
	}
}

// earned computes the earner's credited total from the journal —
// the definition the account surface's earnings number must agree
// with.
func earnedBy(t *testing.T, s *ledger.Store, member string) int64 {
	t.Helper()
	es, err := s.Entries()
	if err != nil {
		t.Fatalf("entries: %v", err)
	}
	var got int64
	for _, e := range es {
		if e.Credit == member && !e.Voided {
			got += e.Groats
		}
	}
	return got
}

func TestGuildStatusEndToEnd(t *testing.T) {
	s := startStatusStack(t)

	// Two metered jobs: the spender debits, the node's member earns
	// (two credit legs — one job's groat leaves no room below zero
	// for the below-floor state later in the flow).
	s.postChat(t)
	statusPoll(
		t,
		"the first spend entry in the journal",
		5*time.Second,
		func() bool {
			bal, err := s.led.Balance(stSpender)
			return err == nil && bal < 0
		},
	)
	s.postChat(t)
	statusPoll(
		t,
		"the second spend entry in the journal",
		5*time.Second,
		func() bool {
			e := earnedBy(t, s.led, stEarner)
			return e >= 2
		},
	)
	replay, err := s.led.ReplayBalances()
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	wantEarn := earnedBy(t, s.led, stEarner)
	if wantEarn <= 0 {
		t.Fatalf(
			"earner's credit legs sum to %d — the job must credit, not void",
			wantEarn,
		)
	}
	if replay[stEarner] != wantEarn {
		t.Fatalf(
			"earner balance %d, want its earnings %d (no other entries exist)",
			replay[stEarner],
			wantEarn,
		)
	}

	t.Run("report matches the journal replay", func(t *testing.T) {
		code, report := runStatusCapture(t, []string{
			"--guildhall", s.srv.URL, "--state", s.state,
		})
		if code != 0 {
			t.Fatalf("exit %d, want 0:\n%s", code, report)
		}
		for _, want := range []string{
			fmt.Sprintf("member:   %s", stEarner),
			fmt.Sprintf("balance:  %d groats", replay[stEarner]),
			"floor:    -100 groats",
			fmt.Sprintf("earnings: %d groats", wantEarn),
		} {
			if !strings.Contains(report, want) {
				t.Errorf("the report lacks %q:\n%s", want, report)
			}
		}
	})

	t.Run("CLI serving state agrees with the capacity ad", func(t *testing.T) {
		// The daemon's word (the control socket) and the
		// guildhall's word (the registry's last advertisement)
		// must say the same thing — one derivation, two skins.
		statusPoll(
			t,
			"control-socket state to agree with the registry",
			5*time.Second,
			func() bool {
				resp, err := ctl.Call(s.sock, "status")
				if err != nil || !resp.OK {
					return false
				}
				n, ok := s.hub.Get(stNodeID)
				if !ok || n.Capacity == nil {
					return false
				}
				if resp.State != n.State ||
					resp.QueueDepth != n.Capacity.Queue.Depth {
					return false
				}
				if len(resp.Models) != len(n.Capacity.Models) {
					return false
				}
				for i, m := range n.Capacity.Models {
					if resp.Models[i] != m.ID {
						return false
					}
				}
				return true
			},
		)
		code, report := runStatusCapture(t, []string{
			"--guildhall", s.srv.URL, "--state", s.state,
		})
		if code != 0 {
			t.Fatalf("exit %d, want 0:\n%s", code, report)
		}
		for _, want := range []string{
			"serving:  active",
			"models:   " + stModel,
			"queue:    0 jobs",
			fmt.Sprintf("node:     %s", stNodeID),
		} {
			if !strings.Contains(report, want) {
				t.Errorf("the report lacks %q:\n%s", want, report)
			}
		}
	})

	t.Run("below floor shows numbers, not an error", func(t *testing.T) {
		// Spend the node's member into its debt — a debit leg the
		// journal holds, as any writer's would be — then raise its
		// floor above the balance. The dispatch gate would refuse
		// the member's next request, and the account surface must
		// show both numbers and exit 0 anyway.
		earn := earnedBy(t, s.led, stEarner)
		if err := s.led.EnsureMember("carol"); err != nil {
			t.Fatalf("ensure carol: %v", err)
		}
		if _, err := s.led.Append(ledger.Entry{
			Debit: stEarner, Credit: "carol", Groats: earn * 2, Kind: "spend",
		}); err != nil {
			t.Fatalf("debit append: %v", err)
		}
		bal, err := s.led.Balance(stEarner)
		if err != nil || bal >= 0 {
			t.Fatalf("earner balance %d, %v; want negative", bal, err)
		}
		if err := s.led.SetFloor(stEarner, bal+1); err != nil {
			t.Fatalf("set floor: %v", err)
		}
		code, report := runStatusCapture(t, []string{
			"--guildhall", s.srv.URL, "--state", s.state,
		})
		if code != 0 {
			t.Fatalf(
				"exit %d, want 0 — a below-floor member is a fact, not a failure:\n%s",
				code,
				report,
			)
		}
		for _, want := range []string{
			fmt.Sprintf("balance:  %d groats", bal),
			fmt.Sprintf("floor:    %d groats", bal+1),
		} {
			if !strings.Contains(report, want) {
				t.Errorf("the report lacks %q:\n%s", want, report)
			}
		}
	})

	t.Run("the retracted account page answers the mux's 404", func(t *testing.T) {
		// #158: no member-authenticated HTML remains. The route is
		// unmounted, and the mux's plain 404 is the honest answer.
		req, err := http.NewRequest(http.MethodGet, s.srv.URL+"/account", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+s.earnerKey)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("page status %d, want 404:\n%s", resp.StatusCode, body)
		}
		if strings.Contains(string(body), stEarner) {
			t.Errorf("the retired route leaked the member name:\n%s", body)
		}
	})
}

func TestRunStatusExitCodes(t *testing.T) {
	s := startStatusStack(t)
	loneState := filepath.Join(t.TempDir(), "lone-state")
	if err := os.MkdirAll(loneState, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := creds.SaveNew(
		filepath.Join(loneState, "node.json"), stNodeID, stToken,
	); err != nil {
		t.Fatal(err)
	}

	t.Run("pending_no_node_json", func(t *testing.T) {
		// A live control socket in a dir whose attach never ran (no
		// node.json): the serving half answers, the ledger half
		// skips with the errNoIdentity note, and the command still
		// reports (#250's wait-for-attach posture).
		dir := t.TempDir()
		fake, err := ctl.Listen(
			filepath.Join(dir, "guild.sock"),
			nil,
			func(ctl.Request) ctl.Response {
				return ctl.Response{OK: true, State: protocol.NodeStateActive}
			},
		)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = fake.Close() })
		code, report, errOut := runStatusCaptureErr(t, []string{"--state", dir})
		if code != 0 {
			t.Fatalf("exit %d, want 0:\n%s", code, report)
		}
		if !strings.Contains(report, "serving:") {
			t.Errorf("no serving block:\n%s", report)
		}
		// The skip is observable: the note names the fix on stderr,
		// and no ledger block reached the report.
		if !strings.Contains(errOut, "no node identity") {
			t.Errorf("stderr lacks the skip note:\n%s", errOut)
		}
		if strings.Contains(report, "member:") {
			t.Errorf("a ledger block rendered with no identity:\n%s", report)
		}
	})

	t.Run("ledger half alone answers", func(t *testing.T) {
		// A state dir with an identity but no daemon: no control
		// socket to ask; the ledger half still reports.
		code, report := runStatusCapture(t, []string{
			"--guildhall", s.srv.URL,
			"--state", loneState,
		})
		if code != 0 {
			t.Fatalf("exit %d, want 0:\n%s", code, report)
		}
		if !strings.Contains(report, "member:") {
			t.Errorf("no ledger block:\n%s", report)
		}
	})

	t.Run("both halves down is a failed command", func(t *testing.T) {
		code, _ := runStatusCapture(t, []string{
			"--state", loneState,
			"--guildhall", "http://127.0.0.1:1",
		})
		if code != 1 {
			t.Fatalf("exit %d, want 1", code)
		}
	})

	t.Run("daemon_without_identity", func(t *testing.T) {
		// A state dir whose daemon runs but whose §2 flow never
		// completed (no node.json): the serving half answers, the
		// ledger half skips with a note, and the command still reports.
		// The name stays short on purpose — it becomes the control
		// socket's path, and Unix socket paths are bounded.
		dir := t.TempDir()
		fake, err := ctl.Listen(
			filepath.Join(dir, "guild.sock"),
			nil,
			func(ctl.Request) ctl.Response {
				return ctl.Response{OK: true, State: protocol.NodeStateActive}
			},
		)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = fake.Close() })
		code, report := runStatusCapture(t, []string{
			"--guildhall", s.srv.URL,
			"--state", dir,
		})
		if code != 0 {
			t.Fatalf(
				"exit %d, want 0 — the serving half answers:\n%s",
				code,
				report,
			)
		}
		if !strings.Contains(report, "serving:") {
			t.Errorf("no serving block:\n%s", report)
		}
	})

	t.Run("usage error exits 2", func(t *testing.T) {
		if code, _, _ := execGuild(t, "status", "-bogus"); code != 2 {
			t.Fatalf("exit %d, want 2", code)
		}
	})
}
