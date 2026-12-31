package propose

import (
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/testutil"
	"github.com/mcdonc/inferguild/protocol"
)

func lane(id string) Lane {
	return Lane{
		ID:      id,
		Quant:   "q4_k_m",
		Context: 32768,
		Params:  14,
	}
}

// sent is the fake Sender. CatalogChanged's scan runs on its own
// goroutine while the test reads frames and may flip the failure
// mode; every post-construction access takes mu.
type sent struct {
	mu     sync.Mutex
	frames []*protocol.ModelPropose
	fail   error
	block  chan struct{}
}

func sender(s *sent) Sender {
	return func(p *protocol.ModelPropose) error {
		s.mu.Lock()
		fail, block := s.fail, s.block
		s.mu.Unlock()
		if block != nil {
			<-block
		}
		if fail != nil {
			return fail
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		s.frames = append(s.frames, p)
		return nil
	}
}

// setFail flips the sender's failure mode. It takes mu because a
// test may flip the mode while a scan goroutine is running.
func (s *sent) setFail(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fail = err
}

// count reports how many frames the sender has taken.
func (s *sent) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.frames)
}

// snapshot copies the frames taken so far.
func (s *sent) snapshot() []*protocol.ModelPropose {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.frames)
}

// newProposer builds a proposer over the fake sender — the test
// drives scan() directly, synchronously, the way the poke's
// goroutine would.
func newProposer(
	t *testing.T,
	lanes []Lane,
	cataloged map[string]protocol.ModelEntry,
	s *sent,
) *Proposer {
	t.Helper()
	return New(Config{
		Lanes:  lanes,
		Engine: "llama.cpp",
		Cataloged: func(model string) (protocol.ModelEntry, bool) {
			e, ok := cataloged[model]
			return e, ok
		},
		Send: sender(s),
		VRAM: func() int { return 24576 },
	})
}

func TestProposesDeclaredFacts(t *testing.T) {
	s := &sent{}
	p := newProposer(t, []Lane{lane("qwen3-14b-q4")},
		map[string]protocol.ModelEntry{}, s)
	p.scan()
	if s.count() != 1 {
		t.Fatalf("sent %d proposals, want 1", s.count())
	}
	d := s.snapshot()[0]
	if d.Model != "qwen3-14b-q4" ||
		d.Quant != "q4_k_m" || d.Context != 32768 ||
		d.Params != 14 || d.VRAMTotalMB != 24576 ||
		d.Engine != "llama.cpp" {
		t.Fatalf("draft lost its fields: %+v", d)
	}
	if d.Container != "" || len(d.Files) != 0 {
		t.Fatalf("the draft carries measured facts: %+v", d)
	}
	if err := protocol.ValidateModelPropose(d); err != nil {
		t.Fatalf("draft is not wire-clean: %v", err)
	}
}

func TestUnstatedFactsRideAsZero(t *testing.T) {
	l := Lane{ID: "appliance", Quant: "q4_0", Context: 8192}
	s := &sent{}
	p := New(Config{
		Lanes:  []Lane{l},
		Engine: "llama.cpp",
		Cataloged: func(string) (protocol.ModelEntry, bool) {
			return protocol.ModelEntry{}, false
		},
		Send: sender(s),
	})
	p.scan()
	if s.count() != 1 {
		t.Fatalf("sent %d proposals, want 1", s.count())
	}
	d := s.snapshot()[0]
	if d.Params != 0 || d.VRAMTotalMB != 0 {
		t.Fatalf(
			"unstated facts carried %d params and %d MB — zero is the "+
				"honest unstated value",
			d.Params, d.VRAMTotalMB,
		)
	}
}

func TestNilVRAMSourceAnswersZero(t *testing.T) {
	l := lane("appliance")
	s := &sent{}
	p := New(Config{
		Lanes:  []Lane{l},
		Engine: "llama.cpp",
		Cataloged: func(string) (protocol.ModelEntry, bool) {
			return protocol.ModelEntry{}, false
		},
		Send: sender(s),
	})
	p.scan()
	if s.count() != 1 || s.snapshot()[0].VRAMTotalMB != 0 {
		t.Fatalf("a nil VRAM source proposed %+v", s.snapshot())
	}
}

func TestLaneSkipsWithoutFacts(t *testing.T) {
	cases := map[string]Lane{
		"no quant":   {ID: "m", Context: 8192, Params: 14},
		"no context": {ID: "m", Quant: "q4", Params: 14},
	}
	for name, l := range cases {
		s := &sent{}
		p := newProposer(t, []Lane{l}, map[string]protocol.ModelEntry{}, s)
		p.scan()
		if s.count() != 0 {
			t.Errorf("%s: a proposal went out", name)
		}
	}
}

func TestSkipsCataloged(t *testing.T) {
	s := &sent{}
	p := newProposer(t, []Lane{lane("m")},
		map[string]protocol.ModelEntry{
			"m": {ID: "m", Quant: "q4_k_m", Context: 32768},
		}, s)
	p.scan()
	if s.count() != 0 {
		t.Fatal("a cataloged id proposed")
	}
}

func TestNoResendOfSameFacts(t *testing.T) {
	s := &sent{}
	p := newProposer(t, []Lane{lane("m")}, map[string]protocol.ModelEntry{}, s)
	p.scan()
	p.scan()
	if s.count() != 1 {
		t.Fatalf("the same facts were sent %d times, want 1", s.count())
	}

	// A changed fact re-proposes: the founder's queue learns the
	// member's new word.
	changed := lane("m")
	changed.Params = 32
	p.lanes = []Lane{changed}
	p.scan()
	if s.count() != 2 {
		t.Fatalf("changed facts were not re-proposed (%d sends)", s.count())
	}
}

func TestVRAMChangeReproposes(t *testing.T) {
	vram := 24576
	s := &sent{}
	p := New(Config{
		Lanes:  []Lane{lane("m")},
		Engine: "llama.cpp",
		Cataloged: func(string) (protocol.ModelEntry, bool) {
			return protocol.ModelEntry{}, false
		},
		Send: sender(s),
		VRAM: func() int { return vram },
	})
	p.scan()
	p.scan()
	if s.count() != 1 {
		t.Fatalf("the same VRAM was sent %d times, want 1", s.count())
	}
	vram = 49152
	p.scan()
	if s.count() != 2 {
		t.Fatalf("the measured VRAM change was not re-proposed (%d)",
			s.count())
	}
}

func TestFailedSendNotRemembered(t *testing.T) {
	s := &sent{fail: errors.New("no live guildhall session")}
	p := newProposer(t, []Lane{lane("m")}, map[string]protocol.ModelEntry{}, s)
	p.scan()
	if s.count() != 0 {
		t.Fatal("a failed send was counted as sent")
	}

	s.setFail(nil)
	p.send = sender(s)
	p.scan()
	if s.count() != 1 {
		t.Fatal("the unsent draft was not retried on the next catalog")
	}
}

func TestCollapseGuard(t *testing.T) {
	cases := map[string]struct {
		entry     protocol.ModelEntry
		lane      Lane
		wantWarn  bool
		wantFacts []string
	}{
		"context collapse": {
			entry: protocol.ModelEntry{
				ID: "m", Quant: "q4_k_m", Context: 131072,
			},
			lane:      lane("m"),
			wantWarn:  true,
			wantFacts: []string{"cataloged_context=131072", "lane_context=32768"},
		},
		"quant collapse": {
			entry: protocol.ModelEntry{
				ID: "m", Quant: "q8_0", Context: 32768,
			},
			lane:      lane("m"),
			wantWarn:  true,
			wantFacts: []string{"cataloged_quant=q8_0", "lane_quant=q4_k_m"},
		},
		"case-only quant": {
			entry: protocol.ModelEntry{
				ID: "m", Quant: "Q4_K_M", Context: 32768,
			},
			lane:     lane("m"),
			wantWarn: false,
		},
		"true duplicate": {
			entry: protocol.ModelEntry{
				ID: "m", Quant: "q4_k_m", Context: 32768,
			},
			lane:     lane("m"),
			wantWarn: false,
		},
		"no-facts lane": {
			entry: protocol.ModelEntry{
				ID: "m", Quant: "q4_k_m", Context: 32768,
			},
			lane:     Lane{ID: "m"},
			wantWarn: false,
		},
	}
	for name, tc := range cases {
		var buf strings.Builder
		s := &sent{}
		p := New(Config{
			Lanes:  []Lane{tc.lane},
			Engine: "llama.cpp",
			Cataloged: func(model string) (protocol.ModelEntry, bool) {
				return tc.entry, true
			},
			Send: sender(s),
			Log:  slog.New(slog.NewTextHandler(&buf, nil)),
		})
		p.scan()
		if s.count() != 0 {
			t.Errorf("%s: a proposal went out for a cataloged id", name)
		}
		log := buf.String()
		warned := strings.Contains(log, "different serving config")
		if warned != tc.wantWarn {
			t.Errorf("%s: warned=%v, want %v (log: %q)",
				name, warned, tc.wantWarn, log)
			continue
		}
		for _, fact := range tc.wantFacts {
			if !strings.Contains(log, fact) {
				t.Errorf("%s: the log lacks %q (log: %q)",
					name, fact, log)
			}
		}
	}
}

func TestMalformedDraftRefuses(t *testing.T) {
	// A lane whose facts pass the builder but not the validator is
	// near-unreachable; the honest trigger here is the validator's
	// own floor — an empty engine family makes the draft malformed,
	// and nothing is sent.
	l := lane("m")
	s := &sent{}
	p := New(Config{
		Lanes: []Lane{l},
		Cataloged: func(string) (protocol.ModelEntry, bool) {
			return protocol.ModelEntry{}, false
		},
		Send: sender(s),
		VRAM: func() int { return 24576 },
	})
	p.scan()
	if s.count() != 0 {
		t.Fatalf("a malformed draft sent %d proposals, want 0", s.count())
	}
}

func TestCatalogChangedAbsorbsPoke(t *testing.T) {
	block := make(chan struct{})
	s := &sent{block: block}
	p := newProposer(t, []Lane{lane("m")}, map[string]protocol.ModelEntry{}, s)
	p.CatalogChanged()
	p.CatalogChanged() // absorbed: the scan is running
	close(block)
	// The scan is a goroutine; wait for the frame to land.
	testutil.Poll(t, "the scan to propose", 2*time.Second,
		func() bool { return s.count() == 1 })
}

// TestCatalogChangedRunsOffTheCaller pins the poke's goroutine: the
// scan does not block the caller even when the hall is slow.
func TestCatalogChangedRunsOffTheCaller(t *testing.T) {
	block := make(chan struct{})
	s := &sent{block: block}
	p := newProposer(t, []Lane{lane("m")}, map[string]protocol.ModelEntry{}, s)
	start := time.Now()
	p.CatalogChanged()
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("CatalogChanged blocked for %v", elapsed)
	}
	close(block)
	testutil.Poll(t, "the scan to propose", 2*time.Second,
		func() bool { return s.count() == 1 })
}
