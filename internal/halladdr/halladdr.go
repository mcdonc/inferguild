// Package halladdr is the one place the guildhall's default
// address is defined (#194). The hall's listen default and every
// guild CLI's connect default take their numbers from here, so the
// two ends of the wire cannot drift: move the port in one place and
// both ends move with it.
//
// 8080 is the most contested port on any dev box, so it is not the
// default. 8093 belongs to no framework, and the production hall
// already listens on it.
package halladdr

import (
	"net"
	"strconv"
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
// --guildhall flag names a guildhall.
func Node() string {
	return "ws://" + Listen() + "/node"
}
