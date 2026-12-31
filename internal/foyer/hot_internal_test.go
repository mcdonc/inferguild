package foyer

import (
	"testing"

	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/protocol"
)

// TestHotContinueArms: the pulse table's skip reasons — a node that
// is not connected and a node serving another model.
func TestHotContinueArms(t *testing.T) {
	cases := []struct {
		name  string
		nodes []hub.Node
	}{
		{
			"disconnected",
			[]hub.Node{{
				ID: "n1", Connected: false, State: protocol.NodeStateActive,
				Capacity: &protocol.Capacity{
					Models: []protocol.ModelSlot{{ID: "mock-8b-q4"}},
				},
			}},
		},
		{
			"other model",
			[]hub.Node{{
				ID: "n1", Connected: true, State: protocol.NodeStateActive,
				Capacity: &protocol.Capacity{
					Models: []protocol.ModelSlot{{ID: "other-model"}},
				},
			}},
		},
		{
			"not active",
			[]hub.Node{{
				ID: "n1", Connected: true, State: protocol.NodeStatePaused,
				Capacity: &protocol.Capacity{
					Models: []protocol.ModelSlot{{ID: "mock-8b-q4"}},
				},
			}},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			nodes, queue := hot(c.nodes, "mock-8b-q4")
			if nodes != 0 || queue != 0 {
				t.Errorf("hot = %d nodes, %d queue", nodes, queue)
			}
		})
	}
}
