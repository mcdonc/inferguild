package protocol

import (
	"encoding/json"
	"fmt"
	"reflect"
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
// TS marshals as RFC3339 — the doc's ISO 8601 UTC shape; decode accepts
// any RFC3339 offset, normalizing is the session layer's call. Tokens
// carried in message bodies are bearer secrets: never log them, never
// echo them.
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
// Frame keeps the original wire bytes so anything that must pass the
// message on (a relay, an audit log) can do so verbatim.
type Unknown struct {
	Envelope
	Frame json.RawMessage `json:"-"`
}

// Marshal encodes one message as a single JSON object frame, after
// checking what a receiver will rely on: current version, non-empty
// type and mid, non-zero ts, and — the real teeth — that the message's
// concrete Go type is the one registered for its wire type.
//
// A mislabeled message is silently *ignored* by receivers (unknown
// types) or silently field-stripped (a struct labeled with the wrong
// known type decodes with every field lost) — send errors with no
// downstream symptom — so they are caught here at the sender instead.
// A decoded *Unknown re-marshals its original frame verbatim; a
// hand-built one is envelope-only.
func Marshal(m Message) ([]byte, error) {
	b, err := frameBytes(m)
	if err != nil {
		return nil, err
	}
	var env Envelope
	if err := json.Unmarshal(b, &env); err != nil {
		return nil, fmt.Errorf("protocol: message has no envelope: %w", err)
	}
	if err := checkEnvelope(env); err != nil {
		return nil, err
	}
	if err := checkLabel(m, env); err != nil {
		return nil, err
	}
	return b, nil
}

// frameBytes returns the bytes to send for m: an Unknown decoded from
// a real frame forwards it verbatim; everything else encodes through
// encoding/json.
func frameBytes(m Message) ([]byte, error) {
	if u, ok := m.(*Unknown); ok && len(u.Frame) > 0 {
		return u.Frame, nil
	}
	b, err := json.Marshal(m)
	if err != nil {
		return nil, fmt.Errorf("protocol: encode: %w", err)
	}
	return b, nil
}

// checkEnvelope enforces the fields every frame carries.
func checkEnvelope(env Envelope) error {
	switch {
	case env.V != Version:
		return fmt.Errorf("protocol: message v=%d, want v=%d", env.V, Version)
	case env.Type == "":
		return fmt.Errorf("protocol: message type is empty")
	case env.MID == "":
		return fmt.Errorf("protocol: message mid is empty")
	case env.TS.IsZero():
		return fmt.Errorf("protocol: message ts is zero")
	}
	return nil
}

// checkLabel enforces the agreement between a message's concrete Go
// type and its wire type. Unknown is exempt from the registry — its
// wire type is unknown by construction — but must not claim a
// registered type, which would marshal a body-less frame of that type.
func checkLabel(m Message, env Envelope) error {
	if u, ok := m.(*Unknown); ok {
		if _, registered := messageTypes[u.Type]; registered {
			return fmt.Errorf("protocol: Unknown with registered type %q — construct the concrete message instead", u.Type)
		}
		return nil
	}
	newMessage, ok := messageTypes[env.Type]
	if !ok {
		return fmt.Errorf("protocol: unregistered message type %q — receivers silently ignore unknown types", env.Type)
	}
	if reflect.TypeOf(m) != reflect.TypeOf(newMessage()) {
		return fmt.Errorf("protocol: %T labeled %q — cross-labeled messages decode with silent field loss", m, env.Type)
	}
	return nil
}

// Decode parses one protocol frame (a single JSON object; PROTOCOL.md,
// Conventions) into a typed Message.
//
// Frames of unregistered type decode to *Unknown with no error (see
// Unknown). Unknown fields are ignored — encoding/json already does
// this, and the tests pin it rather than assume it. A frame with no
// type, malformed JSON, or a known type with wrongly-typed fields
// returns an error; the caller maps that to
// error{code: "bad_message"}.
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
	if env.Type == "" {
		return nil, fmt.Errorf("protocol: frame has no type")
	}
	newMessage, ok := messageTypes[env.Type]
	if !ok {
		return &Unknown{Envelope: env, Frame: append(json.RawMessage(nil), b...)}, nil
	}
	m := newMessage()
	if err := json.Unmarshal(b, m); err != nil {
		return nil, fmt.Errorf("protocol: bad %s message: %w", env.Type, err)
	}
	return m, nil
}
