// Model proposals (PROTOCOL.md §11, issue #119): the node drafts
// its catalog entry from the weights its engine already holds, and
// the founder blesses it hall-side. The frame carries the exact
// fields a catalog ModelEntry needs, measured by the one machine
// that can measure them; quant and context are the member's claim
// — the runtime gates police those, never the founder's eye.
package protocol

import (
	"errors"
	"fmt"
	"strings"
)

// ValidateShardName refuses any manifest file name that is not a
// bare name: separators would walk out of the weights directory
// through a filepath.Join (the drive colon included, on the windows
// build), and NUL or newline would forge a manifest digest's field
// and record separators. Both ends hold the rule — the guildhall
// before it signs a manifest or blesses a proposal, the daemon at
// verify time — because a signature is trusted for who said a
// thing, not for how it was spelled.
func ValidateShardName(name string) error {
	switch {
	case name == "":
		return errors.New("empty file name")
	case name == "." || name == "..":
		return errors.New("file name is a directory alias")
	case strings.ContainsAny(name, "/\\:\x00\n\r"):
		return errors.New(
			"contains a path or record separator — a manifest names bare files",
		)
	}
	return nil
}

// IsSha256 reports whether s is a bare sha256 hex digest — 64 hex
// characters, case-insensitive. The capacity ad's digest carries
// the "sha256:" prefix; a manifest's files[].sha256 does not. Both
// ends check it: the guildhall before it signs, the daemon at
// verify time.
func IsSha256(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if !isHexDigit(s[i]) {
			return false
		}
	}
	return true
}

// isHexDigit reports whether c is a hexadecimal digit: 0-9, a-f,
// or A-F.
func isHexDigit(c byte) bool {
	return '0' <= c && c <= '9' || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F'
}

// MaxProposalIDLen caps the string identity fields a proposal
// carries — the model id, the engine family, and the quant label.
// A proposal is untrusted input destined for a signed catalog and
// a founder's screen; a bounded field is the cheap half of that
// hygiene. The cap is generous: real ids, families, and quants sit
// far below it.
const MaxProposalIDLen = 128

// ModelPropose is the daemon's draft catalog entry (§11), sent when
// a configured model it can hash in place is absent from the signed
// catalog. Member-authenticated: the guildhall accepts it only on a
// session that hello'd (§1) — an unauthenticated session has no member to
// attribute the draft to, and the queue keys on the member.
//
// The fields are the ModelEntry's technical half: Model the
// proposed id, Container the artifact format the engine loads,
// Quant and Context the claimed serving facts, Engine the family
// that serves it, Files the measured set — name, sha256, and size
// per file, hashed in place, never fetched. The policy half —
// tier and price — is the founder's, and never rides this frame.
//
// The declared (appliance) lane (#481) is the same frame with no
// Container and no Files. The model has no local artifact to hash,
// so the proposal carries only the declared facts. The absence of
// files is the appliance provenance the founder sees; no separate
// flag is needed.
type ModelPropose struct {
	Envelope
	Model     string      `json:"model"`
	Container string      `json:"container"`
	Quant     string      `json:"quant"`
	Context   int         `json:"context"`
	Engine    string      `json:"engine"`
	Files     []ModelFile `json:"files"`
}

// ValidateModelPropose checks one proposal's shape (§11). The rules
// are the catalog entry's own, read off the wire: a known container
// format, one file where the format holds one, at least one file
// for safetensors, and every file bare-named, sha256-hashed, and
// sized — the same manifest discipline a blessed entry signs. The
// claimed quant and context must be present: the hall drafts the
// entry verbatim from the frame, and no technical field is
// founder-typed, so an absent claim is a refusal, not a blank.
// The declared lane (#481) is the exception: no container and no
// files, because the model has no local artifact to hash.
func ValidateModelPropose(p *ModelPropose) error {
	if p == nil {
		return fmt.Errorf("proposal: nil")
	}
	if err := bounded("model id", p.Model); err != nil {
		return err
	}
	if err := bounded("quant", p.Quant); err != nil {
		return err
	}
	if err := bounded("engine family", p.Engine); err != nil {
		return err
	}
	if p.Context <= 0 {
		return fmt.Errorf(
			"proposal %s: context %d — a claimed context is positive; the hall "+
				"cannot draft the entry without it",
			p.Model,
			p.Context,
		)
	}
	if err := validateProposalSet(p); err != nil {
		return err
	}
	return validateProposalFiles(p)
}

// validateProposalSet checks the lane's container shape. The
// declared (appliance) lane (#481) carries no container and no
// files, because the model has no local artifact to hash. Every
// other lane names a container whose format fixes the file count
// (#89, #119).
func validateProposalSet(p *ModelPropose) error {
	if p.Container == "" {
		if len(p.Files) != 0 {
			return fmt.Errorf(
				"proposal %s carries %d files but names no container — the "+
					"declared lane carries no files",
				p.Model, len(p.Files),
			)
		}
		return nil
	}
	switch p.Container {
	case ContainerGGUF, ContainerRad:
		if len(p.Files) != 1 {
			return fmt.Errorf(
				"proposal %s carries %d files in its %s set — a container is one "+
					"file",
				p.Model,
				len(p.Files),
				p.Container,
			)
		}
	case ContainerSafetensors, ContainerEXL2, ContainerEXL3, ContainerNVFP4:
		if len(p.Files) < 1 {
			return fmt.Errorf(
				"proposal %s carries no files — a manifest is content-addressed "+
					"or it is nothing",
				p.Model,
			)
		}
		if err := ValidateMarkerSet(p.Container, p.Files); err != nil {
			return fmt.Errorf("proposal %s: %w", p.Model, err)
		}
	default:
		return fmt.Errorf(
			"proposal %s names container %q — the containers the guild blesses "+
				"are gguf, rad, safetensors, exl2, exl3, and nvfp4",
			p.Model,
			p.Container,
		)
	}
	return nil
}

// validateProposalFiles checks each manifest file's own shape:
// bare-named, sha256-hashed, and sized — the discipline both ends
// hold before a manifest is signed or a proposal queued.
func validateProposalFiles(p *ModelPropose) error {
	for i := range p.Files {
		f := &p.Files[i]
		if err := ValidateShardName(f.Name); err != nil {
			return fmt.Errorf("proposal %s file %d: %w", p.Model, i, err)
		}
		if !IsSha256(f.SHA256) {
			return fmt.Errorf(
				"proposal %s file %q sha256 is not 64 hex characters",
				p.Model,
				f.Name,
			)
		}
		if f.Bytes <= 0 {
			return fmt.Errorf(
				"proposal %s file %q has bytes %d — a shard has a size",
				p.Model,
				f.Name,
				f.Bytes,
			)
		}
	}
	return nil
}

func bounded(name, value string) error {
	switch {
	case value == "":
		return fmt.Errorf("proposal: empty %s", name)
	case len(value) > MaxProposalIDLen:
		return fmt.Errorf(
			"proposal: %s is %d bytes — the cap is %d",
			name,
			len(value),
			MaxProposalIDLen,
		)
	}
	return nil
}
