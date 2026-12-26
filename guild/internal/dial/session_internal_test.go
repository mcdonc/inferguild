package dial

import (
	"encoding/json"
	"math"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/mcdonc/inferguild/protocol"
)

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

func decode(t *testing.T, cfg Config, b []byte) (time.Duration, error) {
	t.Helper()
	s := &session{d: New(cfg)}
	return s.heartbeat, s.decodeWelcome(websocket.MessageText, b)
}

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

	for _, heartbeatS := range []int{0, -1, maxHeartbeatS + 1, math.MaxInt} {
		if _, err := decode(t, Config{}, welcomeBytes(t, heartbeatS)); err == nil {
			t.Errorf("heartbeat_s=%d: want rejection, got nil", heartbeatS)
		}
	}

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
