// Package tripwire holds the engine-host rule (#123): the daemon's
// config load refuses an engine url whose host is not local. The
// daemon meters an engine on the member's own machine; an engine on
// a remote host is a forwarding endpoint, and its answers are bytes
// nobody verified. A localhost shim bypasses the rule by
// construction — that residual risk is accepted, and the guild's
// own measurements (#36's plausibility ceiling, #62's admission
// floor) are the answer to it.
//
// The rule ships in the build. A founder who genuinely serves a
// remote engine names an exception in an overlay file, one host at
// a time; a list that fails to load fails the boot loudly, not
// silently.
package tripwire

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/netip"
	"net/url"
	"os"
	"strings"
)

// Lists is the founder's engine-host exceptions. Build one with
// Default; the daemon holds it for the process lifetime.
type Lists struct {
	allowed map[string]bool // remote hosts the founder excepted
}

// Default returns the build's own rule, unextended: no remote host
// is allowed until the founder names one.
func Default() *Lists {
	return &Lists{allowed: make(map[string]bool)}
}

// overlay is the founder's file shape: one JSON object naming the
// engine hosts excepted from the local rule. Unknown keys are
// refused so a typo cannot pass unnoticed.
type overlay struct {
	EngineHostExceptions []string `json:"engine_host_exceptions"`
}

// LoadOverlay reads the founder's overlay file and adds its hosts to
// the exceptions. A bad shape, an empty entry, or a host with a
// scheme or path is refused — the founder hears the exact line at
// boot, where the fix is one edit away.
func (l *Lists) LoadOverlay(path string) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("tripwire: %s: %w", path, err)
	}
	var o overlay
	// Unknown keys refuse: the overlay is one small file, and a
	// typo'd key would otherwise pass as silence.
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&o); err != nil {
		return fmt.Errorf("tripwire: %s: %w", path, err)
	}
	for _, h := range o.EngineHostExceptions {
		host := strings.ToLower(strings.TrimSpace(h))
		if host == "" {
			return fmt.Errorf(
				"tripwire: %s: an engine_host_exceptions entry is empty — "+
					"name the host, e.g. \"10.0.0.5\"",
				path,
			)
		}
		if strings.Contains(host, "://") || strings.Contains(host, "/") {
			return fmt.Errorf(
				"tripwire: %s: engine host %q carries a scheme or path — "+
					"name the bare host",
				path,
				h,
			)
		}
		l.allowed[host] = true
	}
	return nil
}

// AllowHost reports whether host is one of the founder's
// exceptions — a remote engine the founder has decided to allow.
// The rule itself is LocalHost's; this is its one release valve.
func (l *Lists) AllowHost(host string) bool {
	return l.allowed[strings.ToLower(strings.TrimSpace(host))]
}

// LocalHost reports whether host names a machine the daemon can
// meter — loopback, a private or link-local address, or the
// localhost word — and names the class it matched, the refusal's
// honest word. A public address, or any other hostname, is a
// forwarding endpoint: the daemon cannot meter what it cannot
// reach on its own machine. The judgment is the address's own, not
// a DNS lookup — hostnames other than "localhost" refuse, and the
// honest error says to write the address or ask the founder for an
// exception.
func LocalHost(host string) (bool, string) {
	host = strings.ToLower(strings.TrimSpace(host))
	if host == "localhost" {
		return true, "loopback"
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return false, ""
	}
	switch {
	case addr.IsLoopback():
		return true, "loopback"
	case addr.IsPrivate(), addr.IsLinkLocalUnicast():
		return true, "private"
	case addr.Is6() && isULA(addr.As16()):
		return true, "private"
	case addr.IsUnspecified():
		// 0.0.0.0 and :: dial this machine's own stack — local by
		// every reading that matters.
		return true, "this host"
	}
	return false, ""
}

// isULA reports fc00::/7 — the IPv6 unique-local range netip has no
// helper for. An address whose first byte reads fc or fd is a LAN
// of one's own, not a ride across the internet.
func isULA(a [16]byte) bool {
	return a[0] == 0xfc || a[0] == 0xfd
}

// HostOf returns the host of one engine URL — the daemon's config
// check reads this, so the refusal judges the host, never the
// scheme or port. A URL without a host refuses (the caller's
// misconfiguration rule); ok is false when engineURL does not parse.
func HostOf(engineURL string) (string, bool) {
	s := engineURL
	if !strings.Contains(s, "://") {
		s = "http://" + s
	}
	// Split off any port or path the operator pasted, so the rule
	// judges bare hosts.
	u, err := url.Parse(s)
	if err != nil {
		return "", false
	}
	host := u.Hostname()
	if host == "" {
		return "", false
	}
	return strings.ToLower(host), true
}
