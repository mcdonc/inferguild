// Command guildhall is the guild's server: sign-in, the model
// catalog, request routing, and the ledger (see README and
// docs/DESIGN.md).
//
// Placeholder main: prints name and version, exits 0. Real behavior
// lands in later subissues — this exists so CI can build and those
// subissues have a home.
package main

import "fmt"

// version is stamped at build time by the Makefile via
// -ldflags "-X main.version=...". "dev" marks an unstamped build.
var version = "dev"

func main() {
	fmt.Println("guildhall", version)
}
