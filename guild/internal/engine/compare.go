// Package engine's slot-comparison helpers: the content-equality
// tests recompute and the advertisement loop read. Split out of
// engine.go for the file-length cap (#9).
package engine

import "github.com/mcdonc/inferguild/protocol"

// equalStrings compares two string lists for content equality.
func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// equalModels compares two slot lists for content equality — the
// "did the advertisement move" half of recompute.
func equalModels(a, b []protocol.ModelSlot) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// equalModelIdentity compares two slot lists for identity equality:
// id and digest — which verified artifact each names. Slot counts
// are deliberately excluded: they move with every job, and the
// benchmark's validity hangs on the artifact, not the load (#43).
func equalModelIdentity(a, b []protocol.ModelSlot) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].ID != b[i].ID || a[i].Digest != b[i].Digest {
			return false
		}
	}
	return true
}
