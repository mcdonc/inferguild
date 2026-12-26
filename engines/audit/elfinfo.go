// DT_NEEDED extraction via debug/elf. The audit reads the dynamic
// section of every shipped ELF; no readelf or patchelf dependency
// rides along, so the same binary audits a bundle on any host (the
// CI runner, a maker's laptop).
package main

import (
	"debug/elf"
	"fmt"
)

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
