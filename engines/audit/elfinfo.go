// DT_NEEDED extraction via debug/elf. The audit reads the dynamic
// section of every shipped ELF; no readelf or patchelf dependency
// rides along, so the same binary audits a bundle on any host (the
// CI runner, a maker's laptop).
package main

import (
	"debug/elf"
	"fmt"
)

// readNeeded returns the file's DT_NEEDED entries, in link order.
// A non-ELF file (the wrapper script) or a static ELF returns nil:
// nothing to resolve. The caller has already filtered to ELF magic.
func readNeeded(path string) ([]string, error) {
	f, err := elf.Open(path)
	if err != nil {
		// An ELF-magic file debug/elf cannot parse is a corrupted
		// or exotic member: that is a finding, not a skip.
		return nil, fmt.Errorf("not a parseable ELF: %v", err)
	}
	defer f.Close()
	return f.DynString(elf.DT_NEEDED)
}
