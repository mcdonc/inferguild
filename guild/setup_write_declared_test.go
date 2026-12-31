package main

// The setup write tests for the declared facts' gpu and the merged
// lane's intake floors, split from setup_write_test.go when that
// file crossed the 1000-line file-length limit (#481). Same package,
// same helpers: the gpu declaration is the serving box's word, and
// the intake's floor is quant and context.

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/mcdonc/inferguild/guild/internal/engine"
	"github.com/mcdonc/inferguild/protocol"
)

func TestSetupWriteGPUIntake(t *testing.T) {
	state := t.TempDir()
	cfgPath := filepath.Join(state, "engine.json")
	res := mustWrite(t, writeInputFor(state, cfgPath, func(in *writeInput) {
		in.gpuName = "Radeon 780M"
		in.gpuBackend = "vulkan"
		in.gpuMemoryModel = "unified"
	}))
	cfg := bootCheck(t, cfgPath)
	if cfg.GPU == nil || cfg.GPU.Name != "Radeon 780M" {
		t.Fatalf("gpu override not written: %+v", cfg.GPU)
	}
	_ = res
}

func TestSetupWriteGPUVRAMIntake(t *testing.T) {
	state := t.TempDir()
	cfgPath := filepath.Join(state, "engine.json")
	mustWrite(t, writeInputFor(state, cfgPath, func(in *writeInput) {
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

// TestSetupWriteWarnsUndeclaredGPUForRemoteEngine pins #481's
// duty in the merged lane: an engine this machine does not reach
// over the loopback and no gpu declaration draws the warning that
// names the flags; a loopback engine and a declared gpu do not.
func TestSetupWriteWarnsUndeclaredGPUForRemoteEngine(t *testing.T) {
	state := t.TempDir()
	// Each case writes a fresh config: a declared gpu stands once
	// written, and one case's declaration must not silence the next.
	warned := func(in func(*writeInput)) bool {
		cfgPath := filepath.Join(t.TempDir(), "engine.json")
		res := mustWrite(t, writeInputFor(state, cfgPath, in))
		for _, w := range res.Warnings {
			if strings.Contains(w, "no gpu is declared") {
				return true
			}
		}
		return false
	}
	if !warned(func(in *writeInput) {
		in.engineURL = "http://box.local:8080"
	}) {
		t.Fatal("a remote engine with no declaration drew no warning")
	}
	if warned(func(in *writeInput) {
		in.engineURL = "http://box.local:8080"
		in.gpuName = "Radeon 780M"
		in.gpuBackend = "vulkan"
		in.gpuMemoryModel = "unified"
	}) {
		t.Fatal("a declared gpu drew the warning")
	}
	if warned(func(in *writeInput) {
		in.engineURL = "http://127.0.0.1:8000"
	}) {
		t.Fatal("a loopback engine drew the warning")
	}
	if warned(func(in *writeInput) {
		in.engineURL = "localhost:8000"
	}) {
		t.Fatal("a loopback host drew the warning")
	}
	if !warned(func(in *writeInput) {
		in.engineURL = "box.local:8080"
	}) {
		t.Fatal("a scheme-less remote engine drew no warning")
	}
}

func TestSetupWriteRefusesNegativeParams(t *testing.T) {
	state := t.TempDir()
	cfgPath := filepath.Join(state, "engine.json")
	_, err := writeInto(t, writeInputFor(state, cfgPath, func(in *writeInput) {
		in.params = -5
	}))
	if err == nil || !strings.Contains(err.Error(), "negative") {
		t.Fatalf("err: %v", err)
	}
}

func TestSetupWriteRefusesNegativeGPUVRAM(t *testing.T) {
	state := t.TempDir()
	cfgPath := filepath.Join(state, "engine.json")
	_, err := writeInto(t, writeInputFor(state, cfgPath, func(in *writeInput) {
		in.gpuName = "Radeon 780M"
		in.gpuBackend = "vulkan"
		in.gpuMemoryModel = "unified"
		in.gpuVRAM = -1024
	}))
	if err == nil || !strings.Contains(err.Error(), "negative") {
		t.Fatalf("err: %v", err)
	}
}

func TestSetupWriteDeclaredRungReattachesAfterBlessing(t *testing.T) {
	state := t.TempDir()
	cfgPath := filepath.Join(state, "engine.json")
	persistEntry(t, state, declaredEntry())
	res := mustWrite(t, writeInputFor(state, cfgPath, nil))
	if res.CatalogCheck != checkMatched {
		t.Fatalf("the blessed declared entry did not match: %+v", res)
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

// TestValidateGPUArms pins every refusal the gpu declaration's
// intake gate (#481) can answer: whole when present, and never
// negative memory. The declaration is optional for every config
// (#539).
func TestValidateGPUArms(t *testing.T) {
	path := filepath.Join(t.TempDir(), "engine.json")
	// Absent: the OS probe labels the node; nothing refuses.
	if err := (engineFile{}).validateGPU(path); err != nil {
		t.Fatalf("absent declaration refused: %v", err)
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
	// A whole declaration on an ordinary config passes.
	f := engineFile{GPU: &gpuOverride{
		Name: "Radeon 780M", Backend: "vulkan",
		MemoryModel: "unified", VRAMTotalMB: 24576,
	}}
	if err := f.validateGPU(path); err != nil {
		t.Fatalf("whole declaration: %v", err)
	}
}

// TestCheckLanesRefusesTheHashLaneFields pins the write path's
// refusal (#539, #566): container, path, and file claim nothing
// now, and checkLanes — which setup write's boot-path validation
// still routes through — refuses them with the fix named. The
// serve path strips instead (TestLoadEngineConfigStripsLanes).
func TestCheckLanesRefusesTheHashLaneFields(t *testing.T) {
	cases := []struct {
		name string
		m    engine.ModelSpec
		want string
	}{
		{
			name: "a container",
			m:    engine.ModelSpec{ID: "m", Container: "gguf"},
			want: "container",
		},
		{
			name: "a path",
			m:    engine.ModelSpec{ID: "m", Path: "/w"},
			want: "path",
		},
		{
			name: "a file",
			m:    engine.ModelSpec{ID: "m", File: "x.gguf"},
			want: "file",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := checkLanes(tc.m, "engine.json")
			if err == nil || !strings.Contains(err.Error(), tc.want) ||
				!strings.Contains(err.Error(), "no longer hashes") {
				t.Fatalf("err: %v", err)
			}
		})
	}
}

// TestCheckLanesNegativeContext pins the declared lane's own boot
// refusal: the window is a token count.
func TestCheckLanesNegativeContext(t *testing.T) {
	if err := checkLanes(
		engine.ModelSpec{ID: "m", Context: -1},
		"engine.json",
	); err == nil || !strings.Contains(err.Error(), "negative context") {
		t.Fatalf("negative context: %v", err)
	}
	if err := checkLanes(
		engine.ModelSpec{ID: "m", Context: 8192},
		"engine.json",
	); err != nil {
		t.Fatalf("a plain declared model refused: %v", err)
	}
}

// TestValidateModelsRefusesNegativeParams pins the params floor:
// a parameter count is a count, and zero is the unstated value.
func TestValidateModelsRefusesNegativeParams(t *testing.T) {
	f := engineFile{
		Identity: "eng", URL: "http://e",
		Models: []engine.ModelSpec{{ID: "m", Params: -1}},
	}
	err := f.validateModels("engine.json")
	if err == nil || !strings.Contains(err.Error(), "negative params") {
		t.Fatalf("err: %v", err)
	}
	f.Models[0].Params = 14
	if err := f.validateModels("engine.json"); err != nil {
		t.Fatalf("positive params refused: %v", err)
	}
}
