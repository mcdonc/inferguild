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
