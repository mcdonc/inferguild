// Package mdns resolves ".local" engine hostnames on the LAN. A
// member's engine may live under an mDNS name (the Olares pattern:
// "app-olares.local"), and the system resolver a Go dialer reaches
// answers such names over plain DNS only: the local name server
// answers SERVFAIL, the probe fails, and the node never serves
// (#522). The same name resolves on the machine — curl and the
// browsers ask the name service switch, which hands ".local" names
// to the mDNS responder.
//
// The fix lives in the dialer, not in the request: a transport whose
// dialer queries the mDNS multicast group for the name (UDP
// 224.0.0.251:5353), takes the responder's A or AAAA answer, and
// dials the address it heard. The request keeps its url, so the
// engine's Host header stays the .local name the member configured.
// Only names that end in .local and are not address literals pass
// through the query; every other dial is untouched.
package mdns

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"
)

// resolveTimeout bounds one multicast exchange. The query goes out
// once; an answer lands in this window or not at all. Two seconds
// stay inside the probe's own request budget (engine.RequestTimeout,
// ten seconds at the default) with room for the one system lookup
// that follows when no responder answers.
const resolveTimeout = 2 * time.Second

// maxCacheTTL caps how long a resolved address is remembered. A real
// answer carries its own TTL (capped — a DHCP renewal on the engine
// host must surface inside a few minutes); the system fallback has
// no TTL to read and sits at the cap.
const maxCacheTTL = 5 * time.Minute

// mdnsPeer is the mDNS multicast group the query is written to
// (RFC 6762 §4): one UDP datagram to 224.0.0.251:5353, no retry
// logic — the answer lands in the window or the system resolver is
// asked instead.
var mdnsPeer = &net.UDPAddr{IP: net.IPv4(224, 0, 0, 251), Port: 5353}

// system is the process-wide resolver. Every engine-dialing client
// builds on it through Transport, so their lookups share one cache.
var system = &resolver{
	base:    &net.Dialer{},
	open:    openQuerier,
	sys:     systemLookup,
	now:     time.Now,
	cache:   map[string]cacheEntry{},
	timeout: resolveTimeout,
}

// Transport returns an http.Transport whose dialer resolves .local
// names over mDNS before asking the system resolver. A client built
// on it serves the engine url: the supervisor's probes, the job and
// challenge runners, the setup verbs' probe. Nothing else changes —
// proxy settings, TLS, and HTTP/2 come from the default transport.
func Transport() *http.Transport {
	return transportFor(system)
}

// transportFor builds Transport's shape on an injected resolver; the
// tests install one that answers over the loopback instead of the
// LAN.
func transportFor(r *resolver) *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.DialContext = r.dialContext
	return t
}

// resolver answers .local hostnames: one query per fresh name, the
// answer cached for its TTL. The open and sys hooks are the house
// injection seams — the tests install a loopback responder instead
// of the multicast group, and a stub instead of the system resolver.
type resolver struct {
	base *net.Dialer
	open func() (net.PacketConn, net.Addr, error)
	sys  func(ctx context.Context, host string) ([]netip.Addr, error)
	now  func() time.Time
	// timeout bounds one exchange; the prod value is resolveTimeout
	// and the tests shorten it.
	timeout time.Duration

	mu    sync.Mutex
	cache map[string]cacheEntry
}

// cacheEntry is one remembered address: the answer's IP and the
// moment it stops standing.
type cacheEntry struct {
	ip     netip.Addr
	expiry time.Time
}

// dialContext dials addr, resolving a .local host over mDNS and the
// system resolver in turn. A host this resolver does not own — an
// address literal, or a name without the suffix — dials as the
// default dialer does, with the hostname intact.
func (r *resolver) dialContext(
	ctx context.Context, network, addr string,
) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil || !owns(host) {
		return r.base.DialContext(ctx, network, addr)
	}
	ip, err := r.resolve(ctx, host)
	if err != nil {
		return nil, err
	}
	return r.base.DialContext(ctx, network,
		net.JoinHostPort(ip.String(), port))
}

// owns reports whether host is a name this package claims: no
// address literal, a .local suffix after the final dot's trim, and
// something before it. Matching is byte-lower before the compare, so
// "Engine.Box.Local" and its cache entry agree under one key.
func owns(host string) bool {
	if net.ParseIP(host) != nil {
		return false
	}
	h := strings.ToLower(strings.TrimSuffix(host, "."))
	return strings.HasSuffix(h, ".local") && len(h) > len(".local")
}

// resolve answers one .local hostname: the cache first, then the
// multicast exchange, then the system resolver. Only a success is
// remembered — a failed lookup asks again on its next chance, and
// the failure names both attempts it made.
func (r *resolver) resolve(
	ctx context.Context, host string,
) (netip.Addr, error) {
	// The cache key, the query's name, and the answer's name all
	// agree under one spelling: byte-lower, no root dot.
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if ip, ok := r.answer(host); ok {
		return ip, nil
	}
	ip, ttl, err := r.mDNS(ctx, host)
	if err != nil {
		ips, serr := r.sys(ctx, host)
		if serr != nil {
			return netip.Addr{}, fmt.Errorf(
				"%s: no mDNS answer (%s), and the resolver failed: %w",
				host, err.Error(), serr)
		}
		fallback, ok := prefer4(ips)
		if !ok {
			return netip.Addr{}, fmt.Errorf(
				"%s: the resolver answered no address", host)
		}
		ip, ttl = fallback, maxCacheTTL
	}
	r.remember(host, ip, ttl)
	return ip, nil
}

// mDNS runs one exchange: a socket, the query, the first usable
// answer out of the responder's window.
func (r *resolver) mDNS(
	ctx context.Context, host string,
) (netip.Addr, time.Duration, error) {
	conn, peer, err := r.open()
	if err != nil {
		return netip.Addr{}, 0, fmt.Errorf("mdns: no socket: %w", err)
	}
	defer conn.Close()
	return exchange(ctx, conn, peer, host, r.timeout)
}

// exchange writes the query to peer and reads until an address comes
// back or the window closes. The first A answer wins outright; an
// AAAA answer is held until the window ends and serves when no A
// arrived. Packets that are not responses — this socket's own query
// and the other queriers' queries among them — and answers for other
// names are skipped on the same filter as everywhere else:
// matchAnswer.
func exchange(
	ctx context.Context,
	conn net.PacketConn,
	peer net.Addr,
	host string,
	window time.Duration,
) (netip.Addr, time.Duration, error) {
	q, err := encodeQuery(host)
	if err != nil {
		return netip.Addr{}, 0, fmt.Errorf("mdns: query: %w", err)
	}
	if _, err := conn.WriteTo(q, peer); err != nil {
		return netip.Addr{}, 0, fmt.Errorf("mdns: query: %w", err)
	}
	// A ctx that ends mid-window cuts the read short: the watcher
	// closes the deadline from outside and the loop unwinds.
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.SetReadDeadline(time.Now())
		case <-stop:
		}
	}()
	_ = conn.SetReadDeadline(readDeadline(ctx, window))
	buf := make([]byte, 4096)
	var v6 netip.Addr
	var v6ttl time.Duration
	for {
		n, _, err := conn.ReadFrom(buf)
		if err != nil {
			break // the window closed; nothing more arrives
		}
		ip, ttl, ok := matchAnswer(buf[:n], host)
		if !ok {
			continue
		}
		if ip.Is4() {
			return ip, ttl, nil
		}
		if !v6.IsValid() {
			v6, v6ttl = ip, ttl
		}
	}
	if ctx.Err() != nil {
		return netip.Addr{}, 0, fmt.Errorf("mdns: %w", ctx.Err())
	}
	if v6.IsValid() {
		return v6, v6ttl, nil
	}
	return netip.Addr{}, 0, fmt.Errorf(
		"mdns: no answer for %s within %s", host, window)
}

// readDeadline picks the read deadline: the window, cut to a caller
// deadline that ends sooner.
func readDeadline(ctx context.Context, window time.Duration) time.Time {
	d := time.Now().Add(window)
	if end, ok := ctx.Deadline(); ok && end.Before(d) {
		d = end
	}
	return d
}

// matchAnswer filters one packet down to the responder's address
// answer for host: the first A record, else the first AAAA. Other
// names, non-address records, and malformed packets read as no
// answer; the caller keeps waiting.
func matchAnswer(packet []byte, host string) (netip.Addr, time.Duration, bool) {
	rs, err := decodeAnswers(packet)
	if err != nil {
		return netip.Addr{}, 0, false
	}
	var v6 netip.Addr
	var v6ttl time.Duration
	for _, rec := range rs {
		if rec.name != host || !rec.addr.IsValid() {
			continue
		}
		if rec.addr.Is4() {
			return rec.addr, rec.ttl, true
		}
		if !v6.IsValid() {
			v6, v6ttl = rec.addr, rec.ttl
		}
	}
	return v6, v6ttl, v6.IsValid()
}

// answer reads the cache: the host's remembered address, still
// standing.
func (r *resolver) answer(host string) (netip.Addr, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	e, ok := r.cache[host]
	if !ok || r.now().After(e.expiry) {
		return netip.Addr{}, false
	}
	return e.ip, true
}

// remember writes one answer to the cache: its own TTL where the
// record carried one, the cap where it carried more than the cap
// allows. A zero TTL is a goodbye — the record is withdrawn — so
// any remembered address for the host is dropped with it.
func (r *resolver) remember(host string, ip netip.Addr, ttl time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if ttl <= 0 {
		delete(r.cache, host)
		return
	}
	if ttl > maxCacheTTL {
		ttl = maxCacheTTL
	}
	r.cache[host] = cacheEntry{ip: ip, expiry: r.now().Add(ttl)}
}

// systemLookup is the resolver's last resort: the system resolver's
// own answer for the host, both families.
func systemLookup(ctx context.Context, host string) ([]netip.Addr, error) {
	return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
}

// prefer4 takes the first IPv4 address from the system fallback, or
// the first address of any family when it speaks only v6.
func prefer4(ips []netip.Addr) (netip.Addr, bool) {
	for _, ip := range ips {
		if ip.Is4() {
			return ip, true
		}
	}
	if len(ips) > 0 {
		return ips[0], true
	}
	return netip.Addr{}, false
}

// openQuerier opens the exchange socket: an ephemeral UDP port. A
// query from a port outside 5353 reads as a legacy unicast querier
// (RFC 6762 §6.7), and the responders on the LAN answer it directly
// — no bind has to share port 5353 with the mDNS stacks already on
// the host, and no group join decides which interface hears.
func openQuerier() (net.PacketConn, net.Addr, error) {
	conn, err := net.ListenPacket("udp4", ":0")
	return conn, mdnsPeer, err
}

// errShortPacket marks a packet that ends inside a name or record on
// the wire. It is decodeAnswers' own refusal, and matchAnswer reads
// it as no answer for the waiting caller.
var errShortPacket = errors.New("mdns: packet ends mid-name")
