package protocol

import (
	"encoding/json"
	"fmt"
	"time"
)

// Version is the current protocol version (PROTOCOL.md, Conventions:
// Versioning).
const Version = 1

// accepts reports whether a receiver speaking protocol version cur must
// accept peer version v: the current version and the one before it (N−1).
// Version 0 never existed, so while cur is 1 only version 1 is accepted.
func accepts(cur, v int) bool {
	return v == cur || (cur > 1 && v == cur-1)
}

// AcceptsVersion reports whether a receiver at the current protocol
// version accepts a peer's version v: the current version or the one
// before (N−1). Callers reply error{code: "unsupported_version"}
// otherwise. PROTOCOL.md, Conventions: Versioning.
func AcceptsVersion(v int) bool {
	return accepts(Version, v)
}

// Message is any beadle ↔ guildhall frame. Every concrete message embeds
// Envelope, which satisfies the marker.
type Message interface {
	// isMessage marks the protocol message types; it has no behavior.
	// Callers discriminate with a type switch on the concrete types in
	// messages.go.
	isMessage()
}

// Envelope is the frame every message carries: v (protocol version),
// type, mid (opaque message id, unique per sender), ts (ISO 8601 UTC).
// PROTOCOL.md, Conventions: Envelope.
//
// Tokens carried in message bodies are bearer secrets: never log them,
// never echo them.
type Envelope struct {
	V    int       `json:"v"`
	Type string    `json:"type"`
	MID  string    `json:"mid"`
	TS   time.Time `json:"ts"`
}

// isMessage satisfies Message for every struct that embeds Envelope.
func (Envelope) isMessage() {}

// Unknown is the decode result for a frame whose type is not registered.
// Receivers MUST ignore unknown message types (PROTOCOL.md, Conventions:
// Forward compatibility) — returning them as values, instead of an
// error, keeps "ignore" the default path of a caller's type switch.
// It carries the envelope so an auditor can note what was dropped.
type Unknown struct {
	Envelope
}

// Marshal encodes one message as a single JSON object frame, after
// checking the envelope a receiver relies on: current version,
// registered type name, non-empty mid, non-zero ts.
//
// The registry check is the point: a message labeled with an unknown
// type is silently *ignored* by receivers — the one send error with no
// downstream symptom — so it is caught here at the sender instead. A
// deliberately constructed *Unknown is allowed through (a future relay
// may forward frames it does not understand). Marshal cannot catch a
// struct labeled with the wrong *known* type; the golden wire tests
// pin each type's encoding.
func Marshal(m Message) ([]byte, error) {
	b, err := json.Marshal(m)
	if err != nil {
		return nil, fmt.Errorf("protocol: encode: %w", err)
	}
	var env Envelope
	if err := json.Unmarshal(b, &env); err != nil {
		return nil, fmt.Errorf("protocol: message has no envelope: %w", err)
	}
	switch {
	case env.V != Version:
		return nil, fmt.Errorf("protocol: message v=%d, want v=%d", env.V, Version)
	case env.Type == "":
		return nil, fmt.Errorf("protocol: message type is empty")
	case env.MID == "":
		return nil, fmt.Errorf("protocol: message mid is empty")
	case env.TS.IsZero():
		return nil, fmt.Errorf("protocol: message ts is zero")
	}
	if _, isUnknown := m.(*Unknown); !isUnknown {
		if _, ok := messageTypes[env.Type]; !ok {
			return nil, fmt.Errorf("protocol: unregistered message type %q — receivers silently ignore unknown types", env.Type)
		}
	}
	return b, nil
}

// Decode parses one protocol frame (a single JSON object; PROTOCOL.md,
// Conventions) into a typed Message.
//
// Frames of unregistered type decode to *Unknown with no error (see
// Unknown). Unknown fields are ignored — encoding/json already does
// this, and the tests pin it rather than assume it. Structural errors
// (malformed JSON, or a known type with wrongly-typed fields) return
// an error; the caller maps that to error{code: "bad_message"}.
//
// Version acceptance is deliberately not checked here: whether v is
// acceptable is session policy (the N−1 rule, AcceptsVersion), decided
// where the connection is known — hello/welcome negotiate, and
// error{code: "unsupported_version"} is the reply, none of which is
// this package's call.
func Decode(b []byte) (Message, error) {
	var env Envelope
	if err := json.Unmarshal(b, &env); err != nil {
		return nil, fmt.Errorf("protocol: bad frame: %w", err)
	}
	newMessage, ok := messageTypes[env.Type]
	if !ok {
		return &Unknown{Envelope: env}, nil
	}
	m := newMessage()
	if err := json.Unmarshal(b, m); err != nil {
		return nil, fmt.Errorf("protocol: bad %s message: %w", env.Type, err)
	}
	return m, nil
}
