// Command beadle is the node agent a guild member runs on their own
// machine: it offers spare GPU hours to the guild and streams answers
// back over an outbound connection to the guildhall (see README and
// docs/DESIGN.md).
//
// Placeholder main: prints name and version, exits 0. Real behavior
// (guildhall link, engine management) lands in later subissues — this
// exists so CI can build and those subissues have a home.
package main

import "fmt"

// version is stamped at build time by the Makefile via
// -ldflags "-X main.version=...". "dev" marks an unstamped build.
var version = "dev"

func main() {
	fmt.Println("beadle", version)
}
