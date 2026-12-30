package main

// The declared (appliance) lane's setup write tests, split from
// setup_write_test.go when that file crossed the 1000-line
// file-length limit (#481). Same package, same helpers: the lane
// under test is the file-less attach shape, so every test here
// starts from writeInputFor with the container and path cleared
// and the gpu override stated.

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/mcdonc/inferguild/guild/internal/engine"
	"github.com/mcdonc/inferguild/protocol"
)

func TestSetupWriteRefusesDeclaredRungWithoutGPU(t *testing.T) {

	state := t.TempDir()
	cfgPath := filepath.Join(state, "engine.json")
	_, err := writeInto(t, writeInputFor(state, cfgPath, func(in *writeInput) {
		in.container = ""
		in.path = ""
	}))
	if err == nil || !strings.Contains(err.Error(), "gpu override") {
		t.Fatalf("err: %v", err)
	}
}

func TestSetupWriteAllowsDeclaredRungWithGPU(t *testing.T) {
	state := t.TempDir()
	cfgPath := filepath.Join(state, "engine.json")
	res := mustWrite(t, writeInputFor(state, cfgPath, func(in *writeInput) {
		in.container = ""
		in.path = ""
		in.gpuName = "Olares Router GPU"
		in.gpuBackend = "vulkan"
		in.gpuMemoryModel = "unified"
	}))
	if res.HashLane {
		t.Fatalf("declared lane reported as the hash lane: %+v", res)
	}
	cfg := bootCheck(t, cfgPath)
	if cfg.Models[0].Container != "" || cfg.Models[0].Path != "" {
		t.Fatalf("declared model gained a lane fact: %+v", cfg.Models[0])
	}
	if cfg.GPU == nil || cfg.GPU.Name != "Olares Router GPU" {
		t.Fatalf("gpu override not written: %+v", cfg.GPU)
	}
}

func TestSetupWriteDeclaredRungMeasuresNothing(t *testing.T) {
	state := t.TempDir()
	cfgPath := filepath.Join(state, "engine.json")
	// setup write runs the proposal lane's set detection (measure).
	// A declared model names no directory, so there is nothing to
	// measure and the write must not try.
	res := mustWrite(t, writeInputFor(state, cfgPath, func(in *writeInput) {
		in.container = ""
		in.path = ""
		in.measure = true
		in.gpuName = "Radeon 780M"
		in.gpuBackend = "vulkan"
		in.gpuMemoryModel = "unified"
	}))
	if res.HashLane {
		t.Fatalf("declared lane reported as the hash lane: %+v", res)
	}
	bootCheck(t, cfgPath)
}

// declaredEntry is the blessed shape a declared draft of the
// suite's own id produces: the words and the policy, no artifact
// set (#481).
func declaredEntry() protocol.ModelEntry {
	return protocol.ModelEntry{
		ID:      "mock-8b-q4",
		Quant:   "q4_k_m",
		Context: 32768,
	}
}

// TestSetupWriteDeclaredRungReattachesAfterBlessing pins the
// lane's own lifecycle (#481): once the founder blesses the
// file-less entry, the member's accepted catalog carries it, and
// the idempotent re-run — the recipe's appliance section promises
// it — must compare against that entry and pass, not refuse as an
// unservable byte floor.
func TestSetupWriteDeclaredRungReattachesAfterBlessing(t *testing.T) {
	state := t.TempDir()
	cfgPath := filepath.Join(state, "engine.json")
	persistEntry(t, state, declaredEntry())
	res := mustWrite(t, writeInputFor(state, cfgPath, func(in *writeInput) {
		in.container = ""
		in.path = ""
		in.gpuName = "Radeon 780M"
		in.gpuBackend = "vulkan"
		in.gpuMemoryModel = "unified"
	}))
	if res.CatalogCheck != checkMatched {
		t.Fatalf("the blessed declared entry did not match: %+v", res)
	}
	bootCheck(t, cfgPath)
}

// TestSetupWriteDeclaredRungRefusesEntryWithArtifacts pins the
// byte floor's answer to the declared lane: an accepted entry that
// blesses bytes is a bytes contract (#147), and a lane that claims
// none cannot serve it. The guard answers before the prefill can
// promote a sole set's container, and the files-manifest shape —
// a hand-edited founder file, never a draft's product — answers
// the same way (#481, #147).
func TestSetupWriteDeclaredRungRefusesEntryWithArtifacts(t *testing.T) {
	declaredRun := func(t *testing.T, state string) error {
		t.Helper()
		cfgPath := filepath.Join(state, "engine.json")
		_, err := writeInto(t, writeInputFor(state, cfgPath,
			func(in *writeInput) {
				in.container = ""
				in.path = ""
				in.gpuName = "Radeon 780M"
				in.gpuBackend = "vulkan"
				in.gpuMemoryModel = "unified"
			}))
		return err
	}
	t.Run("a sole set", func(t *testing.T) {
		state := t.TempDir()
		persistEntry(t, state, ggufEntry("mock-8b-q4", "mock-8b-q4", 7))
		if err := declaredRun(t, state); err == nil ||
			!strings.Contains(err.Error(), "blesses artifact sets") {
			t.Fatalf("err: %v", err)
		}
	})
	t.Run("several sets", func(t *testing.T) {
		state := t.TempDir()
		twoSets := declaredEntry()
		twoSets.Artifacts = []protocol.ArtifactSet{
			{Format: "gguf", Files: []protocol.ModelFile{
				{Name: "mock-8b-q4.gguf", Bytes: 7},
			}},
			{Format: "safetensors", Files: []protocol.ModelFile{
				{Name: "mock-8b-q4.safetensors", Bytes: 7},
			}},
		}
		persistEntry(t, state, twoSets)
		if err := declaredRun(t, state); err == nil ||
			!strings.Contains(err.Error(), "blesses artifact sets") {
			t.Fatalf("err: %v", err)
		}
	})
	t.Run("a files manifest with no artifact sets", func(t *testing.T) {
		state := t.TempDir()
		filesOnly := declaredEntry()
		filesOnly.Files = []protocol.ModelFile{
			{Name: "mock-8b-q4.gguf", Bytes: 7},
		}
		persistEntry(t, state, filesOnly)
		if err := declaredRun(t, state); err == nil ||
			!strings.Contains(err.Error(), "blesses a files manifest") {
			t.Fatalf("err: %v", err)
		}
	})
}

// TestSetupWriteDeclaredRungRefusesQuantDivergence pins the
// declared lane's word floor: with no bytes to arbitrate, the
// blessed quant governs (#147), and a divergent claim refuses.
func TestSetupWriteDeclaredRungRefusesQuantDivergence(t *testing.T) {
	state := t.TempDir()
	cfgPath := filepath.Join(state, "engine.json")
	persistEntry(t, state, declaredEntry())
	_, err := writeInto(t, writeInputFor(state, cfgPath, func(in *writeInput) {
		in.container = ""
		in.path = ""
		in.quant = "q8_0"
		in.gpuName = "Radeon 780M"
		in.gpuBackend = "vulkan"
		in.gpuMemoryModel = "unified"
	}))
	if err == nil || !strings.Contains(err.Error(), "no bytes to arbitrate") {
		t.Fatalf("err: %v", err)
	}
}

// TestSetupWriteRefusesNegativeGPUVRAM pins the intake refusal:
// a negative --gpu-vram is the member's own typo, named here —
// not an empty override that the boot path misreports later.
func TestSetupWriteRefusesNegativeGPUVRAM(t *testing.T) {
	state := t.TempDir()
	cfgPath := filepath.Join(state, "engine.json")
	_, err := writeInto(t, writeInputFor(state, cfgPath, func(in *writeInput) {
		in.container = ""
		in.path = ""
		in.gpuName = "Radeon 780M"
		in.gpuBackend = "vulkan"
		in.gpuMemoryModel = "unified"
		in.gpuVRAM = -1024
	}))
	if err == nil || !strings.Contains(err.Error(), "negative") {
		t.Fatalf("err: %v", err)
	}
}

// TestValidateGPUArms pins every refusal the gpu override's intake
// gate (#481) can answer: required for the declared lane, whole
// when present, and never negative memory.
func TestValidateGPUArms(t *testing.T) {
	path := filepath.Join(t.TempDir(), "engine.json")
	declared := engineFile{Models: []engine.ModelSpec{{ID: "box-model"}}}
	if err := declared.validateGPU(path); err == nil ||
		!strings.Contains(err.Error(), "needs a gpu override") {
		t.Fatalf("declared without override: %v", err)
	}
	cases := []struct {
		name string
		gpu  gpuOverride
		want string
	}{
		{
			name: "no name",
			gpu:  gpuOverride{Backend: "vulkan", MemoryModel: "unified"},
			want: "names no name",
		},
		{
			name: "no backend",
			gpu:  gpuOverride{Name: "Radeon 780M", MemoryModel: "unified"},
			want: "names no backend",
		},
		{
			name: "bad memory model",
			gpu: gpuOverride{
				Name: "Radeon 780M", Backend: "vulkan", MemoryModel: "shared",
			},
			want: "memory_model",
		},
		{
			name: "negative vram",
			gpu: gpuOverride{
				Name: "Radeon 780M", Backend: "vulkan",
				MemoryModel: "unified", VRAMTotalMB: -1,
			},
			want: "negative",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := engineFile{GPU: &tc.gpu}
			if err := f.validateGPU(path); err == nil ||
				!strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err: %v, want %q", err, tc.want)
			}
		})
	}
	// A whole override on an ordinary config stays optional and
	// passes.
	f := engineFile{GPU: &gpuOverride{
		Name: "Radeon 780M", Backend: "vulkan",
		MemoryModel: "unified", VRAMTotalMB: 24576,
	}}
	if err := f.validateGPU(path); err != nil {
		t.Fatalf("whole override: %v", err)
	}
}

// TestSetupWriteDeclaredGPUIntake pins the override's vram half:
// a stated --gpu-vram lands in the config; the earlier arms pin
// the unstated zero.
func TestSetupWriteDeclaredGPUIntake(t *testing.T) {
	state := t.TempDir()
	cfgPath := filepath.Join(state, "engine.json")
	mustWrite(t, writeInputFor(state, cfgPath, func(in *writeInput) {
		in.container = ""
		in.path = ""
		in.gpuName = "Radeon 780M"
		in.gpuBackend = "vulkan"
		in.gpuMemoryModel = "unified"
		in.gpuVRAM = 16384
	}))
	cfg := bootCheck(t, cfgPath)
	if cfg.GPU == nil || cfg.GPU.VRAMTotalMB != 16384 {
		t.Fatalf("vram not written: %+v", cfg.GPU)
	}
}

// TestSetupWriteRefusesDeclaredWithoutFacts pins the declared
// lane's own intake floor: the proposal drafts from quant and
// context (§11), so a run that states neither refuses.
func TestSetupWriteRefusesDeclaredWithoutFacts(t *testing.T) {
	state := t.TempDir()
	cfgPath := filepath.Join(state, "engine.json")
	_, err := writeInto(t, writeInputFor(state, cfgPath,
		func(in *writeInput) {
			in.container = ""
			in.path = ""
			in.quant = ""
			in.gpuName = "Radeon 780M"
			in.gpuBackend = "vulkan"
			in.gpuMemoryModel = "unified"
		}))
	if err == nil ||
		!strings.Contains(err.Error(), "needs quant and context") {
		t.Fatalf("err: %v", err)
	}
}

// TestSetupWriteDeclaredRungRefusesContextDivergence pins the
// declared branch's word floor on the context side: the match is
// exact at every rung (#147), and judgeWords refuses it here as
// checkWords does at serve time.
func TestSetupWriteDeclaredRungRefusesContextDivergence(t *testing.T) {
	state := t.TempDir()
	cfgPath := filepath.Join(state, "engine.json")
	persistEntry(t, state, declaredEntry())
	_, err := writeInto(t, writeInputFor(state, cfgPath,
		func(in *writeInput) {
			in.container = ""
			in.path = ""
			in.context = 4096
			in.gpuName = "Radeon 780M"
			in.gpuBackend = "vulkan"
			in.gpuMemoryModel = "unified"
		}))
	if err == nil || !strings.Contains(err.Error(), "contradicts") {
		t.Fatalf("err: %v", err)
	}
}

// TestCheckLanesDeclaredArms pins the declared model's boot-path
// refusals: a named file with no directory, and a negative
// context.
func TestCheckLanesDeclaredArms(t *testing.T) {
	f := engineFile{}
	if err := f.checkLanes(
		engine.ModelSpec{ID: "m", File: "x.gguf"},
		"engine.json",
	); err == nil || !strings.Contains(err.Error(), "with no path") {
		t.Fatalf("file without a path: %v", err)
	}
	if err := f.checkLanes(
		engine.ModelSpec{ID: "m", Context: -1},
		"engine.json",
	); err == nil || !strings.Contains(err.Error(), "negative context") {
		t.Fatalf("negative context: %v", err)
	}
}
