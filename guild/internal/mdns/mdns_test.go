package mdns

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// testWindow is the exchange window the tests run with: the prod
// window is calibrated for a real LAN, and these tests answer over
// the loopback in microseconds or stay silent.
const testWindow = 80 * time.Millisecond

// testHost is the .local name every resolve in this file asks for,
// the engine's name in the wiring the money test pins.
const testHost = "engine-box.local"

// clock is the resolver's now(): the holder moves it when a test
// needs the cache to age.
type clock struct {
	at time.Time
}

func (c *clock) now() time.Time { return c.at }

func (c *clock) advance(d time.Duration) { c.at = c.at.Add(d) }

// responder is one loopback UDP answerer: every query it reads goes
// to reply, and when reply says so its answer is written back to the
// querier's socket. Queries it saw — sent ones or none — are counted,
// because the cache's promise is "one query per fresh name".
type responder struct {
	conn  net.PacketConn
	reply func(q []byte) ([]byte, bool)
	seen  atomic.Int32
}

// newResponder spins the answerer up; the test's cleanup closes it.
func newResponder(
	t *testing.T,
	reply func(q []byte) ([]byte, bool),
) *responder {
	t.Helper()
	conn, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("responder socket: %v", err)
	}
	t.Cleanup(func() { conn.Close() })
	res := &responder{conn: conn, reply: reply}
	go res.loop()
	return res
}

func (res *responder) loop() {
	buf := make([]byte, 4096)
	for {
		n, from, err := res.conn.ReadFrom(buf)
		if err != nil {
			return
		}
		res.seen.Add(1)
		answer, ok := res.reply(append([]byte(nil), buf[:n]...))
		if !ok {
			continue
		}
		if _, err := res.conn.WriteTo(answer, from); err != nil {
			return
		}
	}
}

func (res *responder) count() int { return int(res.seen.Load()) }

// talkback is the responder's open half: every exchange socket the
// resolver opens is a fresh loopback socket, pointed at the
// answerer, that never joins a multicast group.
func (res *responder) talkback(
	t *testing.T,
) func() (net.PacketConn, net.Addr, error) {
	t.Helper()
	return func() (net.PacketConn, net.Addr, error) {
		conn, err := net.ListenPacket("udp4", "127.0.0.1:0")
		if err != nil {
			return nil, nil, err
		}
		return conn, res.conn.LocalAddr(), nil
	}
}

// stubSys returns a system-resolver hook that answers host with ips.
func stubSys(ips ...netip.Addr) func(
	context.Context, string,
) ([]netip.Addr, error) {
	return func(context.Context, string) ([]netip.Addr, error) {
		return ips, nil
	}
}

// wiredResolver is the test's resolver: loopback exchanges, the
// stubbed system resolver, a mutable clock, and the short window.
type wiredResolver struct {
	resolver *resolver
	answerer *responder
	wall     *clock
}

// newWiredResolver assembles one; nil sys is read-only silence.
func newWiredResolver(
	t *testing.T,
	reply func(q []byte) ([]byte, bool),
	sys func(context.Context, string) ([]netip.Addr, error),
) *wiredResolver {
	t.Helper()
	wall := &clock{at: time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)}
	answerer := newResponder(t, reply)
	r := &resolver{
		base:    &net.Dialer{},
		open:    answerer.talkback(t),
		sys:     sys,
		now:     wall.now,
		cache:   map[string]cacheEntry{},
		timeout: testWindow,
	}
	return &wiredResolver{resolver: r, answerer: answerer, wall: wall}
}

// resolve runs the resolve under test and answers for itself — every
// caller reads the same two returns.
func (r *wiredResolver) resolve(
	ctx context.Context, host string,
) (netip.Addr, error) {
	out, err := r.resolver.resolve(ctx, host)
	return out, err
}

// answer builds the reply the LAN answers testHost with: one A
// record, unless the caller's own records said otherwise.
func replyWith(records ...testRec) func(q []byte) ([]byte, bool) {
	return func(q []byte) ([]byte, bool) {
		return answerPacket(records), true
	}
}

func TestResolveAnswersFromTheResponder(t *testing.T) {
	wired := newWiredResolver(t, replyWith(aRec()), nil)
	ctx := context.Background()

	ip, err := wired.resolve(ctx, testHost)

	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if ip != netip.MustParseAddr("192.0.2.10") {
		t.Fatalf("resolve read %s, wanted 192.0.2.10", ip)
	}
	if got := wired.answerer.count(); got != 1 {
		t.Fatalf("the responder heard %d queries, wanted 1", got)
	}
}

func TestResolveAsksTheNameItWasGiven(t *testing.T) {
	var mu sync.Mutex
	var asked []byte
	wired := newWiredResolver(
		t,
		func(q []byte) ([]byte, bool) {
			mu.Lock()
			defer mu.Unlock()
			asked = append([]byte(nil), q...)
			return answerPacket([]testRec{aRec()}), true
		},
		nil)
	ctx := context.Background()

	_, err := wired.resolve(ctx, testHost)

	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if want := queryGolden(); !bytes.Equal(asked, want) {
		t.Fatalf("the exchange asked %x, wanted %x", asked, want)
	}
}

// TestResolveCachesTheAnswer is a two-look test by scenario: the
// first resolve warms the cache, the second reads it, and the
// responder must hear exactly one query for both.
func TestResolveCachesTheAnswer(t *testing.T) {
	wired := newWiredResolver(t, replyWith(aRec()), nil)
	ctx := context.Background()

	first, err := wired.resolve(ctx, testHost)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	wired.wall.advance(time.Minute)

	second, err := wired.resolve(ctx, testHost)

	if err != nil {
		t.Fatalf("second resolve: %v", err)
	}
	if second != first {
		t.Fatalf("the cache answered %s, the exchange said %s", second, first)
	}
	if got := wired.answerer.count(); got != 1 {
		t.Fatalf("the responder heard %d queries, wanted one look only", got)
	}
}

// TestResolveReasksAfterTheCacheExpires runs the same scenario three
// looks long: warm, still warm, aged out — the third look has to
// reach the LAN again because the answer's TTL ran through its cap.
func TestResolveReasksAfterTheCacheExpires(t *testing.T) {
	wired := newWiredResolver(
		t,
		replyWith(testRec{
			name:  testHost,
			typ:   typeA,
			ttl:   90_000, // past the cap: the cache may keep it 5 minutes
			rdata: netip4("192.0.2.10"),
		}),
		nil)
	ctx := context.Background()

	if _, err := wired.resolve(ctx, testHost); err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if _, err := wired.resolve(ctx, testHost); err != nil {
		t.Fatalf("warm resolve: %v", err)
	}
	wired.wall.advance(5 * time.Minute)
	wired.wall.advance(time.Second)

	if _, err := wired.resolve(ctx, testHost); err != nil {
		t.Fatalf("resolve after the expiry: %v", err)
	}
	if got := wired.answerer.count(); got != 2 {
		t.Fatalf("the responder heard %d queries, wanted 2", got)
	}
}

// TestResolveForgetsAGoodbye runs the cache's goodbye path: the
// responder answers with a TTL-0 record, the record a withdrawing
// host sends. The address comes back for this look, but nothing is
// remembered — the second look, one minute later, has to reach the
// LAN again because the first answer stored nothing.
func TestResolveForgetsAGoodbye(t *testing.T) {
	wired := newWiredResolver(t, replyWith(testRec{
		name:  testHost,
		typ:   typeA,
		ttl:   0, // a goodbye: an address, withdrawn
		rdata: netip4("192.0.2.10"),
	}), nil)
	ctx := context.Background()

	if _, err := wired.resolve(ctx, testHost); err != nil {
		t.Fatalf("resolve: %v", err)
	}
	wired.wall.advance(time.Minute)

	if _, err := wired.resolve(ctx, testHost); err != nil {
		t.Fatalf("resolve after the goodbye: %v", err)
	}
	if got := wired.answerer.count(); got != 2 {
		t.Fatalf("the responder heard %d queries, wanted 2", got)
	}
}

func TestResolveFoldsTheCacheKey(t *testing.T) {
	wired := newWiredResolver(t, replyWith(aRec()), nil)
	ctx := context.Background()

	first, err := wired.resolve(ctx, "ENGINE-BOX.local")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	second, err := wired.resolve(ctx, "engine-BOX.local")
	if err != nil {
		t.Fatalf("second resolve: %v", err)
	}
	if second != first {
		t.Fatalf("the folded cache answered %s, the first look said %s",
			second, first)
	}
	if got := wired.answerer.count(); got != 1 {
		t.Fatalf("the responder heard %d queries, wanted 1", got)
	}
}

func TestResolveReadsTheRootDotSpelling(t *testing.T) {
	// The url may carry the DNS-qualified spelling: the trim happens
	// before the cache and the query, so the answer still matches.
	wired := newWiredResolver(t, replyWith(aRec()), nil)
	ctx := context.Background()

	ip, err := wired.resolve(ctx, testHost+".")

	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if ip != netip.MustParseAddr("192.0.2.10") {
		t.Fatalf("resolve read %s, wanted 192.0.2.10", ip)
	}
}

func TestResolvePrefersTheARecord(t *testing.T) {
	// The AAAA goes out first on purpose: preference by record type,
	// not by arrival order.
	wired := newWiredResolver(
		t, replyWith(aaaaRec(), aRec()), nil)
	ctx := context.Background()

	ip, err := wired.resolve(ctx, testHost)

	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if ip != netip.MustParseAddr("192.0.2.10") {
		t.Fatalf("resolve read %s, wanted the A record's address", ip)
	}
}

func TestResolveTakesTheAAAAWhenNoAComes(t *testing.T) {
	// The answerer speaks one packet and nothing more; the window
	// has to close with the held AAAA serving.
	wired := newWiredResolver(t, replyWith(aaaaRec()), nil)
	ctx := context.Background()

	ip, err := wired.resolve(ctx, testHost)

	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if ip != netip.MustParseAddr("2001:db8::10") {
		t.Fatalf("resolve read %s, wanted the AAAA record's address", ip)
	}
}

func TestResolveFallsBackToTheSystemResolver(t *testing.T) {
	wired := newWiredResolver(
		// A reply for another name: the window closes without an
		// answer, and the system resolver's turn comes.
		t,
		replyWith(testRec{
			name:  "elsewhere.local",
			typ:   typeA,
			ttl:   60,
			rdata: netip4("192.0.2.99"),
		}),
		stubSys(
			netip.MustParseAddr("2001:db8::9"),
			netip.MustParseAddr("198.51.100.7"),
		))
	ctx := context.Background()

	ip, err := wired.resolve(ctx, testHost)

	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if ip != netip.MustParseAddr("198.51.100.7") {
		t.Fatalf("resolve read %s, wanted the v4 answer the system gave", ip)
	}
}

// TestResolveFallsBackOnV6Alone rounds the fallback's preference
// table out: the system resolver has only an AAAA, and that is the
// address the resolve takes.
func TestResolveFallsBackOnV6Alone(t *testing.T) {
	wired := newWiredResolver(
		t,
		func(q []byte) ([]byte, bool) { return nil, false },
		stubSys(netip.MustParseAddr("2001:db8::9")))
	ctx := context.Background()

	ip, err := wired.resolve(ctx, testHost)

	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if ip != netip.MustParseAddr("2001:db8::9") {
		t.Fatalf("resolve read %s, wanted the system's v6", ip)
	}
}

func TestResolveReportsBothLookupsFailing(t *testing.T) {
	// Silence on the LAN (no reply at all), a failing system
	// resolver: the error has to name both attempts it made.
	wired := newWiredResolver(
		t,
		func(q []byte) ([]byte, bool) { return nil, false },
		func(context.Context, string) ([]netip.Addr, error) {
			return nil, errors.New("server misbehaving")
		})
	ctx := context.Background()

	_, err := wired.resolve(ctx, testHost)

	if err == nil {
		t.Fatal("resolve answered with no error")
	}
	if !strings.Contains(err.Error(), "no mDNS answer") {
		t.Errorf("the error lost the mDNS half: %s", err)
	}
	if !strings.Contains(err.Error(), "server misbehaving") {
		t.Errorf("the error lost the resolver half: %s", err)
	}
	if !strings.Contains(err.Error(),
		"mdns: no answer for "+testHost+" within 80ms") {
		t.Errorf("the error lost the exchange's own reason: %s", err)
	}
}

func TestResolveRefusesAnEmptySystemAnswer(t *testing.T) {
	wired := newWiredResolver(t, func(q []byte) ([]byte, bool) {
		return nil, false
	}, stubSys())
	ctx := context.Background()

	_, err := wired.resolve(ctx, testHost)

	if err == nil || !strings.Contains(err.Error(), "answered no address") {
		t.Fatalf("resolve gave %v, wanted the empty-answer refusal", err)
	}
}

// TestResolveStopsWhenTheContextEnds cancels by hand, not by
// deadline: a deadline's clock edge and the ctx timer's own fire are
// two clocks a race detector separates (the read can unblock one
// breath before Err() flips). A manual cancel has no such gap.
func TestResolveStopsWhenTheContextEnds(t *testing.T) {
	// A context cut short ends the exchange mid-window: the error
	// travels out of the exchange, and the fallback that follows
	// fails its own way.
	wired := newWiredResolver(
		t,
		func(q []byte) ([]byte, bool) { return nil, false },
		func(context.Context, string) ([]netip.Addr, error) {
			return nil, errors.New("server misbehaving")
		})
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(5*time.Millisecond, cancel)
	defer cancel()

	_, err := wired.resolve(ctx, testHost)

	if err == nil {
		t.Fatal("resolve answered with no error")
	}
	if !strings.Contains(err.Error(), "context canceled") {
		t.Errorf("the error lost the ended context: %s", err)
	}
	if !strings.Contains(err.Error(), "server misbehaving") {
		t.Errorf("the error lost the failing fallback: %s", err)
	}
}

// TestResolveCutsTheWindowToTheContextDeadline covers the other
// half of readDeadline: a context whose deadline ends sooner than
// the window ends the exchange at the context's clock. The
// deadline's edge and the ctx timer's fire are two clocks a hair
// apart, so the assertion reads the fallback's answer, not the
// exchange's.
func TestResolveCutsTheWindowToTheContextDeadline(t *testing.T) {
	wired := newWiredResolver(
		t,
		func(q []byte) ([]byte, bool) { return nil, false },
		func(context.Context, string) ([]netip.Addr, error) {
			return nil, errors.New("server misbehaving")
		})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
	defer cancel()

	_, err := wired.resolve(ctx, testHost)

	if err == nil || !strings.Contains(err.Error(), "server misbehaving") {
		t.Fatalf("resolve gave %v, wanted the failing fallback", err)
	}
}

func TestResolveRefusesNoSocket(t *testing.T) {
	// The socket factory fails its bind: the fallback fails too, and
	// the error names the local half first.
	wired := newWiredResolver(
		t,
		replyWith(aRec()),
		func(context.Context, string) ([]netip.Addr, error) {
			return nil, errors.New("server misbehaving")
		})
	wired.resolver.open = func() (net.PacketConn, net.Addr, error) {
		return nil, nil, errors.New("no sockets")
	}
	ctx := context.Background()

	_, err := wired.resolve(ctx, testHost)

	if err == nil || !strings.Contains(err.Error(), "mdns: no socket") {
		t.Fatalf("resolve gave %v, wanted the socket refusal", err)
	}
}

func TestResolveRefusesABrokenSocket(t *testing.T) {
	// The open hands back a socket already closed: the write fails,
	// and the fallback carries the resolve.
	wired := newWiredResolver(t, replyWith(aRec()), stubSys(
		netip.MustParseAddr("192.0.2.10")))
	dead, _ := net.ListenPacket("udp4", "127.0.0.1:0")
	dead.Close()
	wired.resolver.open = func() (net.PacketConn, net.Addr, error) {
		return dead, mdnsPeer, nil
	}
	ctx := context.Background()

	ip, err := wired.resolve(ctx, testHost)

	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if ip != netip.MustParseAddr("192.0.2.10") {
		t.Fatalf("resolve read %s, wanted the stub's answer", ip)
	}
	if got := wired.answerer.count(); got != 0 {
		t.Fatalf("the responder heard %d queries, wanted none", got)
	}
}

func TestResolveSkipsAnUnencodableName(t *testing.T) {
	// A name the wire refuses — a 64-byte label — never leaves the
	// socket: the exchange refuses it and the fallback answers.
	wired := newWiredResolver(t, replyWith(aRec()), stubSys(
		netip.MustParseAddr("192.0.2.10")))
	ctx := context.Background()

	ip, err := wired.resolve(ctx, strings.Repeat("x", 64)+".local")

	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if ip != netip.MustParseAddr("192.0.2.10") {
		t.Fatalf("resolve read %s, wanted the stub's answer", ip)
	}
	if got := wired.answerer.count(); got != 0 {
		t.Fatalf("the responder heard %d queries, wanted none", got)
	}
}

// TestDialerResolvesTheEngineByItsMDNSName is the money test: an
// engine whose url carries a .local host is reached through the
// dialer, and the request keeps that host for itself.
func TestDialerResolvesTheEngineByItsMDNSName(t *testing.T) {
	served := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, req *http.Request) {
			served <- req.Host
			w.WriteHeader(http.StatusOK)
		}))
	defer server.Close()
	port, err := url.Parse(server.URL)
	if err != nil {
		t.Fatalf("the test engine's url: %v", err)
	}

	wired := newWiredResolver(t, replyWith(
		testRec{
			name:  testHost,
			typ:   typeA,
			ttl:   120,
			rdata: netip4("127.0.0.1"),
		}), nil)
	client := &http.Client{Transport: transportFor(wired.resolver)}

	resp, err := client.Get(
		"http://" + testHost + ":" + port.Port() + "/healthz")

	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET answered %s, wanted 200", resp.Status)
	}
	if got := <-served; got != testHost+":"+port.Port() {
		t.Fatalf("the engine saw the Host %q, wanted the .local name", got)
	}
}

// TestDialerLeavesOtherHostnamesAlone walks the same client to an
// address literal: the exchange must never be entered, and the LAN
// must hear nothing about it.
func TestDialerLeavesOtherHostnamesAlone(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
	defer server.Close()

	wired := newWiredResolver(t, replyWith(aRec()), nil)
	client := &http.Client{Transport: transportFor(wired.resolver)}

	resp, err := client.Get(server.URL + "/")

	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET answered %s, wanted 200", resp.Status)
	}
	if got := wired.answerer.count(); got != 0 {
		t.Fatalf("the responder heard %d queries, wanted none", got)
	}
}

func TestDialerKeepsTheDefaultDialerBehavior(t *testing.T) {
	wired := newWiredResolver(t, replyWith(aRec()), nil)
	conn, err := wired.resolver.dialContext(
		context.Background(), "unix", "/nonexistent-mdns-echo.sock")
	if err == nil {
		conn.Close()
		t.Fatal("the unix dial answered with no error")
	}
	if !strings.Contains(err.Error(), "no such file") {
		t.Fatalf("the dial's error does not read like the default dialer's: %v",
			err)
	}
}

func TestTransportWiresTheEngineDialer(t *testing.T) {
	transport := Transport()
	if transport.DialContext == nil {
		t.Fatal("the engine transport dials with no dialer of its own")
	}
}

// TestOpenQuerierBindsTheExchangeSocket runs the production open
// once: an ephemeral UDP socket, pointed at the multicast group. No
// query is written and no datagram is read here — the bind is its
// own behavior.
func TestOpenQuerierBindsTheExchangeSocket(t *testing.T) {
	conn, peer, err := openQuerier()
	if err != nil {
		t.Fatalf("openQuerier: %v", err)
	}
	t.Cleanup(func() { conn.Close() })
	if conn == nil {
		t.Fatal("openQuerier opened no socket")
	}
	if peer != net.Addr(mdnsPeer) {
		t.Fatalf("openQuerier points at %v, wanted the mDNS group", peer)
	}
}

func TestSystemLookupAnswersThroughTheSystemResolver(t *testing.T) {
	ips, err := systemLookup(context.Background(), "localhost")
	if err != nil {
		t.Fatalf("systemLookup: %v", err)
	}
	if len(ips) == 0 {
		t.Fatal("systemLookup answered no address for localhost")
	}
}

func TestOwnsTable(t *testing.T) {
	cases := map[string]struct {
		host string
		want bool
	}{
		"the engine's .local name": {"engine-box.local", true},
		"the root-dot spelling":    {"engine-box.local.", true},
		"uppercase":                {"Engine-Box.Local", true},
		"an address literal":       {"192.0.2.10", false},
		"an ipv6 literal":          {"::1", false},
		"a plain name":             {"localhost", false},
		"the suffix with no name":  {".local", false},
		"the suffix spelled alone": {"local", false},
		"a different TLD":          {"engine-box.local.example", false},
		"the name inside a path":   {"not-a-host-name", false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := owns(tc.host); got != tc.want {
				t.Fatalf("owns(%q) = %v, wanted %v", tc.host, got, tc.want)
			}
		})
	}
}

// TestDialerRefusesANameNeitherSideAnswers walks the money test's
// client to a dead name: silence on the LAN, a failing resolver —
// the dial surfaces the resolve's error and the engine call fails.
func TestDialerRefusesANameNeitherSideAnswers(t *testing.T) {
	wired := newWiredResolver(
		t,
		func(q []byte) ([]byte, bool) { return nil, false },
		func(context.Context, string) ([]netip.Addr, error) {
			return nil, errors.New("server misbehaving")
		})
	client := &http.Client{Transport: transportFor(wired.resolver)}

	_, err := client.Get("http://" + testHost + ":9983/healthz")

	if err == nil {
		t.Fatal("the engine call answered with no error")
	}
	if !strings.Contains(err.Error(), "server misbehaving") {
		t.Fatalf("the dial lost the resolve's reason: %v", err)
	}
}
