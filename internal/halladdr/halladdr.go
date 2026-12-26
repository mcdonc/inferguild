// Package halladdr is the one place the guildhall's default
// address is defined (#194). The hall's listen default and every
// guild CLI's connect default take their numbers from here, so the
// two ends of the wire cannot drift: move the port in one place and
// both ends move with it.
//
// 8080 is the most contested port on any dev box, so it is not the
// default. 8093 belongs to no framework.
package halladdr

import (
	"net"
	"strconv"
	"strings"
)

// Port is the hall's default port.
const Port = 8093

// Listen is the default listen address: loopback on Port. The
// guildhall's --addr default and the NixOS module's listenAddress
// default both name it.
func Listen() string {
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(Port))
}

// Base is the default HTTP base URL the guild's member and founder
// verbs dial when no --hall flag and no $GUILD_HALL names a hall.
func Base() string {
	return "http://" + Listen()
}

// Node is the default /node dial URL the daemon dials when no
// --hall flag names a guildhall.
func Node() string {
	return "ws://" + Listen() + "/node"
}

// NodeURL derives the /node dial URL from a hall's base URL. http
// upgrades to ws and https to wss (only as the scheme, never
// mid-string), a path prefix survives, and /node lands at the end
// unless the URL already ends with it. An empty base is the dev
// base, so NodeURL("") is Node(). A URL already in socket shape —
// ws or wss ending in /node — passes through: the serve lines
// printed before #395 carried that shape, and they keep working.
// The cost is one ambiguous input: a base whose own path ends in
// /node is read as already in socket shape, and its socket is the
// base itself.
func NodeURL(base string) string {
	u := strings.TrimRight(base, "/")
	if u == "" {
		return Node()
	}
	switch {
	case strings.HasPrefix(u, "http://"):
		u = "ws://" + strings.TrimPrefix(u, "http://")
	case strings.HasPrefix(u, "https://"):
		u = "wss://" + strings.TrimPrefix(u, "https://")
	}
	if !strings.HasSuffix(u, "/node") {
		u += "/node"
	}
	return u
}
