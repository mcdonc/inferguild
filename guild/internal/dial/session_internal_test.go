package dial

import (
	"encoding/json"
	"math"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/mcdonc/inferguild/protocol"
)

// welcomeBytes builds the wire form of a welcome with the given
// heartbeat_s — the exact bytes a guildhall sends.
func welcomeBytes(t *testing.T, heartbeatS int) []byte {
	t.Helper()
	w := &protocol.Welcome{
		Envelope: protocol.Envelope{
			V:    protocol.Version,
			Type: protocol.TypeWelcome,
			MID:  "w",
			TS:   time.Now().UTC(),
		},
		HeartbeatS: heartbeatS,
		ServerTime: time.Now().UTC(),
	}
	b, err := json.Marshal(w)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// decode runs decodeWelcome on wire bytes with a fresh session.
func decode(t *testing.T, cfg Config, b []byte) (time.Duration, error) {
	t.Helper()
	s := &session{d: New(cfg)}
	return s.heartbeat, s.decodeWelcome(websocket.MessageText, b)
}

// TestDecodeWelcomeWireCadence pins the contract the Config override
// hides from every behavioral test: with no override, the wire's
// heartbeat_s — in seconds — is the capacity cadence. This is the
// test that catches a dropped seconds conversion; the e2e
// TestWireHeartbeatHonored would not (a 1ns storm still delivers
// frames) — the pair covers it, and this file owns the math.
func TestDecodeWelcomeWireCadence(t *testing.T) {
	for _, tc := range []struct {
		heartbeatS int
		want       time.Duration
	}{
		{1, 1 * time.Second},
		{2, 2 * time.Second},
		{10, 10 * time.Second},
	} {
		got, err := decode(t, Config{}, welcomeBytes(t, tc.heartbeatS))
		if err != nil {
			t.Fatalf("heartbeat_s=%d: %v", tc.heartbeatS, err)
		}
		if got != tc.want {
			t.Errorf(
				"heartbeat_s=%d: cadence = %v, want %v",
				tc.heartbeatS,
				got,
				tc.want,
			)
		}
	}
}

// TestDecodeWelcomeRejectsBadHeartbeats pins the guard's edges: a
// missing/zero heartbeat and an insane one are rejections, and the
// rejection happens before the time.Duration arithmetic — the value
// that used to wrap negative and panic NewTicker.
func TestDecodeWelcomeRejectsBadHeartbeats(t *testing.T) {
	// math.MaxInt is an untyped constant with a platform-dependent
	// value, so the literal compiles on 32- and 64-bit alike; on
	// 64-bit it is the exact value that wraps the Duration
	// arithmetic negative, and on 32-bit the maxHeartbeatS bound
	// catches it first — the rejection is what must hold on both.
	for _, heartbeatS := range []int{0, -1, maxHeartbeatS + 1, math.MaxInt} {
		if _, err := decode(t, Config{}, welcomeBytes(t, heartbeatS)); err == nil {
			t.Errorf("heartbeat_s=%d: want rejection, got nil", heartbeatS)
		}
	}
	// The boundary itself is accepted.
	if got, err := decode(
		t,
		Config{},
		welcomeBytes(t, maxHeartbeatS),
	); err != nil {
		t.Fatalf("heartbeat_s=maxHeartbeatS: %v", err)
	} else if got != time.Duration(maxHeartbeatS)*time.Second {
		t.Errorf("heartbeat_s=maxHeartbeatS: cadence = %v", got)
	}
}

// TestDecodeWelcomeOverride pins the override's precedence: a
// positive Config.Heartbeat replaces the wire value.
func TestDecodeWelcomeOverride(t *testing.T) {
	got, err := decode(
		t,
		Config{Heartbeat: 25 * time.Millisecond},
		welcomeBytes(t, 10),
	)
	if err != nil {
		t.Fatal(err)
	}
	if got != 25*time.Millisecond {
		t.Errorf("cadence = %v, want the 25ms override", got)
	}
}
