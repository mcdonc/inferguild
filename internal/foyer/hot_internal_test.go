package foyer

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mcdonc/inferguild/internal/catalog"
	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/protocol"
)

// TestHotContinueArms: the pulse table's three skip reasons — a node
// that is not connected, a node serving another model, and a node
// serving the model at a digest the manifest does not back.
func TestHotContinueArms(t *testing.T) {
	dir := t.TempDir()
	doc := catalog.Document{
		Version: 1,
		Models: []protocol.ModelEntry{{
			ID: "mock-8b-q4", Quant: "q4_0", Context: 8192,
			TierMin: "t1",
			Files: []protocol.ModelFile{{
				Name:   "mock-8b-q4.gguf",
				SHA256: strings.Repeat("9f2c", 16),
				Bytes:  1048576,
				URL:    "https://hall.example/w/mock-8b-q4.gguf",
			}},
		}},
	}
	b, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "catalog.json")
	if err := os.WriteFile(path, b, 0600); err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(dir, "key.pem")
	if _, err := catalog.GenerateKey(keyPath); err != nil {
		t.Fatal(err)
	}
	cat, err := catalog.Open(catalog.Config{Path: path, KeyPath: keyPath})
	if err != nil {
		t.Fatal(err)
	}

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
			"unadvertised digest",
			[]hub.Node{{
				ID: "n1", Connected: true, State: protocol.NodeStateActive,
				Capacity: &protocol.Capacity{
					Models: []protocol.ModelSlot{{
						ID:     "mock-8b-q4",
						Digest: "sha256:" + strings.Repeat("00", 32),
					}},
				},
			}},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			nodes, queue := hot(c.nodes, cat, "mock-8b-q4")
			if nodes != 0 || queue != 0 {
				t.Errorf("hot = %d nodes, %d queue", nodes, queue)
			}
		})
	}
}
