package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/mcdonc/inferguild/internal/catalog"
	"github.com/mcdonc/inferguild/internal/credstore"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/testutil"
	"github.com/mcdonc/inferguild/protocol"
)

// The daemon's own boot and serve arms (#443): runServer end to end,
// then its faulted boots one refusal at a time.

// TestMain holds the binary's SIGTERM drain (#529). The shutdown
// tests below signal this process's own PID, and a signal that
// lands when no other handler is registered would take the
// default disposition and kill the whole test binary — the CI
// signature is a bare "signal: terminated" with no FAIL line. The
// drain is registered before any test runs and never stopped, so
// a handler is present for the binary's whole life: the worst a
// mistimed signal can do is fail the test that sent it. SIGINT is
// deliberately left undrained, so Ctrl-C still stops a hung run.
func TestMain(m *testing.M) {
	drain := make(chan os.Signal, 1)
	signal.Notify(drain, syscall.SIGTERM)
	os.Exit(m.Run())
}

// TestStraySIGTERMIsAbsorbed pins the drain's contract: a
// SIGTERM delivered while no daemon is running must land on
// TestMain's channel, not on the default disposition. Without
// the drain this test kills the whole binary, so its passing is
// the proof the class is gone.
func TestStraySIGTERMIsAbsorbed(t *testing.T) {
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	// Surviving past the send is the assertion: without a drain
	// the default disposition kills the process outright, well
	// inside this window.
	time.Sleep(200 * time.Millisecond)
}

// daemonDir builds a bootable daemon directory: ledger, catalog,
// key, probes, release set.
func daemonDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	entry := protocol.ModelEntry{
		ID: "m-7b", Quant: "q4_0", Context: 8192,
		Price: protocol.Price{InPer1k: 1, OutPer1k: 2},
	}
	doc := catalog.Document{Version: 2, Models: []protocol.ModelEntry{entry}}
	b, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "catalog.json"), b,
		0o644); err != nil {
		t.Fatal(err)
	}
	pubPEM, err := catalog.GenerateKey(
		filepath.Join(dir, "key.pem"))
	if err != nil {
		t.Fatal(err)
	}
	probes := `{"version":1,"models":[{"model":"m-7b",
		"variants":[[{"id":"p_c","kind":"canary","messages":
		[{"role":"user","content":"Say gamma."}],
		"max_tokens":8}]]}]}`
	if err := os.WriteFile(filepath.Join(dir, "probes.json"),
		[]byte(probes), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "backup"), 0o700); err != nil {
		t.Fatal(err)
	}
	// A minimal release set: one artifact, its checksums, the
	// stamped version.
	rel := filepath.Join(dir, "release")
	if err := os.Mkdir(rel, 0o700); err != nil {
		t.Fatal(err)
	}
	art := []byte("an artifact")
	sum := sha256.Sum256(art)
	if err := os.WriteFile(
		filepath.Join(rel, "guild-linux-amd64.tar.gz"),
		art, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rel, "SHA256SUMS"),
		[]byte(fmt.Sprintf(
			"%x  guild-linux-amd64.tar.gz\n", sum)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rel, "guild.version"),
		[]byte("v0.1.0-test"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(
		filepath.Join(rel, "guild-engine-signing.pub"),
		pubPEM, 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// freeAddr picks a loopback address with no listener on it.
func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	return addr
}

// bootServer runs runServer to completion and returns its exit
// code. The refusal cases exit on their own; the caller asserts.
func bootServer(cfg serverCfg) int {
	exit := make(chan int, 1)
	go func() { exit <- runServer(cfg) }()
	select {
	case code := <-exit:
		return code
	case <-time.After(20 * time.Second):
		return -1
	}
}

// waitServing polls the foyer until it answers. The condition is an
// HTTP round trip, so it re-checks at the interval the daemon's own
// boot pace justifies, not the helpers' 2ms in-memory floor.
func waitServing(t *testing.T, base string) {
	t.Helper()
	if !testutil.WaitUntilEvery(10*time.Second, 20*time.Millisecond,
		func() bool {
			resp, err := http.Get(base + "/")
			if err != nil {
				return false
			}
			_ = resp.Body.Close()
			return resp.StatusCode == http.StatusOK
		}) {
		t.Fatalf("the foyer never answered at %s", base)
	}
}

func TestRunServerBootsAndServesUntilSignal(t *testing.T) {
	dir := daemonDir(t)
	addr := freeAddr(t)
	cfg := serverCfg{
		addr: addr, ledgerPath: filepath.Join(dir, "ledger.db"),
		catalogPath:    filepath.Join(dir, "catalog.json"),
		catalogKeyPath: filepath.Join(dir, "key.pem"),
		challengesPath: filepath.Join(dir, "probes.json"),
		guildName:      "testguild",
		backupDir:      filepath.Join(dir, "backup"),
		backupInterval: time.Hour,
		releaseDir:     filepath.Join(dir, "release"),
		rate:           1, floor: 1, maxTokS: 8,
		challengeInterval: time.Hour, challengeRotate: 24 * time.Hour,
		absence: absenceCfg{ownerAfter: time.Hour,
			modelAfter: time.Hour, sweep: time.Hour},
		sweep: sweepCfg{interval: time.Hour},
	}
	exit := make(chan int, 1)
	go func() { exit <- runServer(cfg) }()
	waitServing(t, "http://"+addr)

	// A node session: hello, welcome, capacity — the tracker's
	// advertised arm rides the capacity frame.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	dctx, dcancel := context.WithTimeout(ctx, 5*time.Second)
	conn, _, err := websocket.Dial(dctx, "ws://"+addr+"/node", nil)
	dcancel()
	if err != nil {
		t.Fatalf("dial /node: %v", err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "done")
	led, err := ledger.Open(ctx, cfg.ledgerPath)
	if err != nil {
		t.Fatal(err)
	}
	defer led.Close()
	store := credstore.NewNodeTokens(led)
	if err := store.Mint(ctx, "n_boot", "tok_boot"); err != nil {
		t.Fatal(err)
	}
	hello := &protocol.Hello{
		Envelope: protocol.Envelope{
			V: protocol.Version, Type: protocol.TypeHello,
			MID: "m_boot", TS: time.Now().UTC(),
		},
		NodeID: "n_boot", Token: "tok_boot",
	}
	hb, err := protocol.Marshal(hello)
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Write(ctx, websocket.MessageText, hb); err != nil {
		t.Fatalf("hello: %v", err)
	}
	typ, wb, rerr := conn.Read(ctx)
	if rerr != nil {
		t.Fatalf("welcome read: %v", rerr)
	}
	msg, derr := protocol.Decode(wb)
	if derr != nil || typ != websocket.MessageText {
		t.Fatalf("welcome: %v %v", typ, derr)
	}
	if _, ok := msg.(*protocol.Welcome); !ok {
		t.Fatalf("want welcome frame, got %T", msg)
	}
	cap := &protocol.Capacity{
		Envelope: protocol.Envelope{
			V: protocol.Version, Type: protocol.TypeCapacity,
			MID: "m_cap", TS: time.Now().UTC(),
		},
		State: protocol.NodeStateActive,
		GPU: protocol.GPUReport{
			Name:        "Test GPU",
			Backend:     "cpu",
			MemoryModel: protocol.MemoryModelDiscrete,
			VRAMTotalMB: 100,
			VRAMFreeMB:  50,
		},
		Bench: map[string]float64{"m-7b_tok_s": 31},
		Models: []protocol.ModelSlot{{ID: "m-7b",
			Assurance: protocol.AssuranceLegacyHashVerified, SlotsFree: 2}},
		Queue: protocol.QueueReport{Depth: 1},
	}
	cb, err := protocol.Marshal(cap)
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Write(ctx, websocket.MessageText, cb); err != nil {
		t.Fatalf("capacity: %v", err)
	}
	// Let the hub read the frame before the signal lands.
	time.Sleep(300 * time.Millisecond)

	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatalf("SIGTERM: %v", err)
	}
	select {
	case code := <-exit:
		if code != 0 {
			t.Fatalf("exit %d, want 0", code)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("the daemon never exited on SIGTERM")
	}
}

func TestRunServerServesTLS(t *testing.T) {
	dir := daemonDir(t)
	certPEM, keyPEM := selfSignedCert(t)
	certPath := filepath.Join(dir, "cert.pem")
	keyPath := filepath.Join(dir, "tlskey.pem")
	if err := os.WriteFile(certPath, certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	addr := freeAddr(t)
	cfg := serverCfg{
		addr: addr, ledgerPath: filepath.Join(dir, "ledger.db"),
		catalogPath:    filepath.Join(dir, "catalog.json"),
		catalogKeyPath: filepath.Join(dir, "key.pem"),
		tlsCert:        certPath, tlsKeyPath: keyPath,
		guildName: "testguild", rate: 1, floor: 1, maxTokS: 8,
		challengeInterval: time.Hour,
		challengeRotate:   24 * time.Hour,
		absence: absenceCfg{ownerAfter: time.Hour,
			modelAfter: time.Hour, sweep: time.Hour},
		sweep:          sweepCfg{interval: time.Hour},
		backupInterval: time.Hour,
		backupDir:      filepath.Join(dir, "backup"),
	}
	exit := make(chan int, 1)
	go func() { exit <- runServer(cfg) }()
	// The TLS listener answers a plain handshake attempt.
	testutil.Poll(
		t, "the TLS listener to accept a plain dial", 10*time.Second,
		func() bool {
			c, err := net.DialTimeout("tcp", addr, time.Second)
			if err != nil {
				return false
			}
			c.Close()
			return true
		},
	)
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case code := <-exit:
		if code != 0 {
			t.Fatalf("exit %d, want 0", code)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("the TLS daemon never exited")
	}
}

func TestRunServerRefusesAtBoot(t *testing.T) {
	dir := daemonDir(t)
	busy := freeAddr(t)
	ln, err := net.Listen("tcp", busy)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	underFile := filepath.Join(dir, "plain", "snapshot")
	if err := os.WriteFile(filepath.Join(dir, "plain"), []byte("x"),
		0o600); err != nil {
		t.Fatal(err)
	}
	// Each refusal boots against its own ledger: a failure path
	// leaves the previous one open, and two daemons on one store
	// would race the WAL.
	badCat := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(badCat, []byte("not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	seed := filepath.Join(dir, "seed.json")
	if err := os.WriteFile(seed, []byte("not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	badRelease := filepath.Join(dir, "badrelease")
	if err := os.Mkdir(badRelease, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(badRelease, "rogue.txt"),
		[]byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	badKey := filepath.Join(dir, "badkey.pem")
	if err := os.WriteFile(badKey, []byte("not a pem"), 0o600); err != nil {
		t.Fatal(err)
	}
	healthy := serverCfg{
		ledgerPath:     filepath.Join(dir, "ledger.db"),
		catalogPath:    filepath.Join(dir, "catalog.json"),
		catalogKeyPath: filepath.Join(dir, "key.pem"),
		guildName:      "testguild",
		rate:           1, floor: 1, maxTokS: 8,
		challengeInterval: time.Hour, challengeRotate: 24 * time.Hour,
		absence: absenceCfg{ownerAfter: time.Hour,
			modelAfter: time.Hour, sweep: time.Hour},
		sweep: sweepCfg{interval: time.Hour},
	}
	for i, tc := range []struct {
		name string
		mut  func(c *serverCfg)
	}{
		{"no ledger", func(c *serverCfg) { c.ledgerPath = "" }},
		{"ledger would not open", func(c *serverCfg) {
			c.ledgerPath = dir // a directory: the store cannot open it
		}},
		{"node seed refused", func(c *serverCfg) {
			c.nodeTokensPath = seed
		}},
		{"member seed refused", func(c *serverCfg) {
			c.auth = true
			c.memberTokensPath = seed
		}},
		{"curated stores refused", func(c *serverCfg) {
			c.catalogPath = badCat
		}},
		{"listener busy", func(c *serverCfg) { c.addr = busy }},
		{"backup dir refused", func(c *serverCfg) {
			c.backupDir = underFile
		}},
		{"release set refused", func(c *serverCfg) {
			c.releaseDir = badRelease
		}},
		{"trust root key refused", func(c *serverCfg) {
			// The catalog key feeds the derived trust root too:
			// a bad one refuses the boot even with no catalog
			// file, because the route guild attach pins would
			// serve nothing.
			c.catalogPath = ""
			c.catalogKeyPath = badKey
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := healthy
			if c.ledgerPath != "" && c.ledgerPath != dir {
				c.ledgerPath = fmt.Sprintf(
					"%s.%d.db", c.ledgerPath, i)
			}
			tc.mut(&c)
			if code := bootServer(c); code != 1 {
				t.Fatalf("exit %d, want 1", code)
			}
		})
	}
}

// TestRunServerServesTheDerivedTrustRoot pins the #596 shape: with
// no release dir staged, the hall still serves the catalog trust
// root at the route guild attach pins, derived from the catalog
// key. The half members pin is always the half that signs.
func TestRunServerServesTheDerivedTrustRoot(t *testing.T) {
	dir := daemonDir(t)
	addr := freeAddr(t)
	cfg := serverCfg{
		addr: addr, ledgerPath: filepath.Join(dir, "ledger.db"),
		catalogPath:    filepath.Join(dir, "catalog.json"),
		catalogKeyPath: filepath.Join(dir, "key.pem"),
		guildName:      "testguild",
		rate:           1, floor: 1, maxTokS: 8,
		challengeInterval: time.Hour, challengeRotate: 24 * time.Hour,
		absence: absenceCfg{ownerAfter: time.Hour,
			modelAfter: time.Hour, sweep: time.Hour},
		sweep: sweepCfg{interval: time.Hour},
	}
	exit := make(chan int, 1)
	go func() { exit <- runServer(cfg) }()
	waitServing(t, "http://"+addr)

	resp, err := http.Get("http://" + addr + "/release/" + trustRootFile)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d, want 200", resp.StatusCode)
	}
	priv, err := catalog.LoadPrivateKey(filepath.Join(dir, "key.pem"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(body, catalog.PublicKeyPEM(priv)) {
		t.Fatalf("served trust root is not the derived half:\n%s", body)
	}

	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case code := <-exit:
		if code != 0 {
			t.Fatalf("exit %d, want 0", code)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("the daemon never exited")
	}
}

// runDaemonExit drives the cobra root with the given flags and
// returns the exit code the run set.
func runDaemonExit(args ...string) int {
	t := args
	_ = t
	root := newRootCmd()
	root.SetArgs(args)
	exitCode = 0
	if err := root.Execute(); err != nil {
		return 1
	}
	return exitCode
}

func TestRunDaemonFlagRefusals(t *testing.T) {
	dir := daemonDir(t)
	badCfg := filepath.Join(dir, "bad.yaml")
	if err := os.WriteFile(badCfg, []byte(":\tnot yaml"), 0o644); err != nil {
		t.Fatal(err)
	}
	base := []string{
		"--ledger", filepath.Join(dir, "l.db"),
		"--sweep-interval", "1h",
	}
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"config refused", []string{"--config", badCfg}},
		{"invite settings refused", []string{
			"--smtp-from", "founder@example.com"}},
		{"notify settings refused", []string{
			"--notify-from", "founder@example.com"}},
		{"absence settings refused", []string{
			"--absence-owner-after", "-1h"}},
		{"sweep settings refused", []string{
			"--sweep-interval", "0s"}},
		{"draw cap refused", []string{"--draw-cap-default", "-1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := append(append([]string{}, base...), tc.args...)
			if code := runDaemonExit(args...); code != 2 {
				t.Fatalf("exit %d, want 2", code)
			}
		})
	}
}

func TestRunDaemonBootsTheDaemon(t *testing.T) {
	dir := daemonDir(t)
	addr := freeAddr(t)
	args := []string{
		"--ledger", filepath.Join(dir, "l.db"),
		"--catalog", filepath.Join(dir, "catalog.json"),
		"--catalog-key", filepath.Join(dir, "key.pem"),
		"--challenges", filepath.Join(dir, "probes.json"),
		"--backup-dir", filepath.Join(dir, "backup"),
		"--sweep-interval", "1h",
		"--addr", addr,
	}
	exit := make(chan int, 1)
	go func() { exit <- runDaemonExit(args...) }()
	waitServing(t, "http://"+addr)
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case code := <-exit:
		if code != 0 {
			t.Fatalf("exit %d, want 0", code)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("the daemon never exited on SIGTERM")
	}
}

func TestRunServerMigratesPlaintextNodeCredentials(t *testing.T) {
	dir := daemonDir(t)
	lp := filepath.Join(dir, "l.db")
	ctx := context.Background()
	seed, err := ledger.Open(ctx, lp)
	if err != nil {
		t.Fatal(err)
	}
	if err := seed.EnsureMember(ctx, "dev"); err != nil {
		t.Fatal(err)
	}
	// A pre-#244 row: a plaintext token where the fingerprints live.
	if _, err := seed.DB().Exec(
		`INSERT INTO node_tokens (node_id, token, member, issued)
		VALUES ('n_old', 'tok_plain', 'chrism', '2024-01-01')`); err != nil {
		t.Fatal(err)
	}
	seed.Close()

	addr := freeAddr(t)
	exit := make(chan int, 1)
	go func() {
		exit <- runServer(serverCfg{
			addr: addr, ledgerPath: lp,
			guildName: "testguild", rate: 1, floor: 1, maxTokS: 8,
			absence: absenceCfg{ownerAfter: time.Hour,
				modelAfter: time.Hour, sweep: time.Hour},
		})
	}()
	waitServing(t, "http://"+addr)
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case code := <-exit:
		if code != 0 {
			t.Fatalf("exit %d, want 0", code)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("the daemon never exited")
	}
}

func TestRunServerRefusesFaultedStores(t *testing.T) {
	dir := daemonDir(t)
	for _, tc := range []struct {
		name  string
		fault string
	}{
		{"members insert refused", `CREATE TRIGGER no_member
			BEFORE INSERT ON members WHEN NEW.name = 'dev'
			BEGIN SELECT RAISE(ABORT, 'fault: no member'); END`},
		{"node token migration refused", `CREATE TRIGGER no_tok_upd
			BEFORE UPDATE ON node_tokens
			BEGIN SELECT RAISE(ABORT, 'fault: no token update'); END`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lp := filepath.Join(dir, "l."+tc.name+".db")
			ctx := context.Background()
			seed, err := ledger.Open(ctx, lp)
			if err != nil {
				t.Fatal(err)
			}
			if tc.name != "members insert refused" {
				// The dev member lands before the fault: the refusal
				// aims at the daemon's own write.
				if err := seed.EnsureMember(ctx, "dev"); err != nil {
					t.Fatal(err)
				}
				if _, err := seed.DB().Exec(
					`INSERT INTO node_tokens (node_id, token, member, issued)
					VALUES ('n_old', 'tok_plain', 'chrism', '2024-01-01')`,
				); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := seed.DB().Exec(tc.fault); err != nil {
				t.Fatal(err)
			}
			seed.Close()
			if code := bootServer(serverCfg{
				ledgerPath: lp, guildName: "testguild",
				rate: 1, floor: 1, maxTokS: 8,
				absence: absenceCfg{ownerAfter: time.Hour,
					modelAfter: time.Hour, sweep: time.Hour},
			}); code != 1 {
				t.Fatalf("exit %d, want 1", code)
			}
		})
	}
}
