package relay

import (
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/protocol"
)

// #380's accounting, pinned at the source: register takes one of the
// node's slots, unregister gives it back, and a job's exit gives it
// back exactly once — however many terminal or kill paths reach
// unregister for it.

func TestInflightCountTracksJobs(t *testing.T) {
	r := New(Config{Hub: hub.New(hub.Config{})})
	m := newMeter(ApproxCounter{}, 0, time.Now)

	j1 := r.register("j_1", "n_a", "dev", "", "m-q4", "", m)
	j2 := r.register("j_2", "n_a", "dev", "", "m-q4", "", m)
	j3 := r.register("j_3", "n_b", "dev", "", "m-q4", "", m)
	if got := r.inflightOf("n_a"); got != 2 {
		t.Fatalf("n_a in-flight = %d, want 2", got)
	}
	if got := r.inflightOf("n_b"); got != 1 {
		t.Fatalf("n_b in-flight = %d, want 1", got)
	}

	r.unregister(j1)
	r.unregister(j1) // the second path reaching a finished job: no second slot
	if got := r.inflightOf("n_a"); got != 1 {
		t.Fatalf("n_a in-flight after one exit = %d, want 1", got)
	}

	r.unregister(j2)
	r.unregister(j3)
	if got := r.inflightOf("n_a"); got != 0 {
		t.Fatalf("n_a in-flight = %d, want 0", got)
	}
	if got := r.inflightOf("n_b"); got != 0 {
		t.Fatalf("n_b in-flight = %d, want 0", got)
	}
}

// The router's half of #380: judge() skips a node whose
// dispatched-not-terminal jobs have reached the slots its ad
// advertises, and routes it the moment one of them exits. The slot
// carries the weakest rung and the floor asks for nothing, so the
// only thing between the node and a route is the count.
func TestJudgeSkipsANodeAtItsHeadroom(t *testing.T) {
	r := New(Config{Hub: hub.New(hub.Config{})})
	m := newMeter(ApproxCounter{}, 0, time.Now)

	node := hub.Node{
		ID: "n_a", Connected: true, State: protocol.NodeStateActive,
		Capacity: &protocol.Capacity{Models: []protocol.ModelSlot{{
			ID: "m-q4", SlotsFree: 1, Assurance: protocol.AssuranceDeclared,
		}}},
	}

	j := r.register("j_1", "n_a", "dev", "", "m-q4", "", m)
	if v, _ := r.judge(node, "m-q4", 0, false,
		protocol.AssuranceDeclared, ""); v != vSkip {
		t.Fatalf("verdict at headroom = %v, want vSkip", v)
	}
	r.unregister(j)
	if v, rung := r.judge(node, "m-q4", 0, false,
		protocol.AssuranceDeclared, ""); v != vRoute ||
		rung != protocol.AssuranceDeclared {
		t.Fatalf("verdict after the exit = %v/%q, want vRoute/declared", v, rung)
	}
}

// The classifier's half of #380: the only advertising node is active
// with a free slot on paper, but its dispatched job has reached that
// slot. The honest answer is pickNoCapacity — the 503 that says
// "retry later" — not the gate's 404, which reads as "never". The
// moment the job exits, the node counts as free again.
func TestClassifyFailureCallsAFullNodeFull(t *testing.T) {
	r := New(Config{Hub: hub.New(hub.Config{})})
	m := newMeter(ApproxCounter{}, 0, time.Now)

	nodes := []hub.Node{{
		ID: "n_a", Connected: true, State: protocol.NodeStateActive,
		Capacity: &protocol.Capacity{Models: []protocol.ModelSlot{{
			ID: "m-q4", SlotsFree: 1, Assurance: protocol.AssuranceDeclared,
		}}},
	}}

	j := r.register("j_1", "n_a", "dev", "", "m-q4", "", m)
	if got := r.classifyPickFailure(nodes, "m-q4"); got != pickNoCapacity {
		t.Fatalf("classifier at headroom = %v, want pickNoCapacity", got)
	}
	r.unregister(j)
	if got := r.classifyPickFailure(nodes, "m-q4"); got != pickPolicyGated {
		t.Fatalf(
			"classifier after the exit = %v, want pickPolicyGated",
			got,
		)
	}
}
