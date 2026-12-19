package gpu

import (
	"errors"
	"strings"
	"testing"

	"github.com/mcdonc/inferguild/protocol"
)

// fakeSources builds sources whose commands and files answer from
// tables — the parse tests run without the hardware. Commands not
// in the table fail (the tool is absent); files not in the table
// fail (the sysfs node is absent).
func fakeSources(
	goos string,
	cmds map[string]string,
	files map[string]string,
) sources {
	return sources{
		goos: goos,
		run: func(name string, args ...string) (string, error) {
			key := name + " " + strings.Join(args, " ")
			if out, ok := cmds[key]; ok {
				return out, nil
			}
			return "", errors.New("command not found: " + name)
		},
		readFile: func(name string) (string, error) {
			if out, ok := files[name]; ok {
				return out, nil
			}
			return "", errors.New("no such file: " + name)
		},
	}
}

// nvidiaQuery is the probe's nvidia-smi invocation, spelled out for
// the fake command tables.
const nvidiaQuery = "nvidia-smi --query-gpu=name,memory.total,memory.free " +
	"--format=csv,noheader,nounits"

// TestNoSourcesLabelsCPUAndZeroVRAM pins the honest floor: no tool
// answers, so the probe labels cpu with no memory-model override
// (absent = discrete, §3's N−1 rule) and reports zero VRAM — an
// unknown is zero, never a guess.
func TestNoSourcesLabelsCPUAndZeroVRAM(t *testing.T) {
	p := newProbe(fakeSources("linux", nil, nil))
	r := p.probe(Device{})
	if r.Backend != "cpu" || r.Name != "" {
		t.Errorf("label = %+v, want cpu with no name", r)
	}
	if r.MemoryModel != protocol.MemoryModelDiscrete {
		t.Errorf("memory model = %q, want discrete", r.MemoryModel)
	}
	if r.VRAMTotalMB != 0 || r.VRAMFreeMB != 0 {
		t.Errorf(
			"vram = %d/%d, want 0/0 — nothing was measured",
			r.VRAMTotalMB,
			r.VRAMFreeMB,
		)
	}
}

// TestNvidiaLabelAndFreshVRAM pins the nvidia path: the name and
// backend are labeled once, and VRAM is re-read per call — a
// source whose numbers move reports the moved numbers, and one
// that stops answering falls back to zero (absent beats stale).
func TestNvidiaLabelAndFreshVRAM(t *testing.T) {
	cmds := map[string]string{
		nvidiaQuery: "NVIDIA GeForce RTX 4090, 24564, 4100",
	}
	p := newProbe(fakeSources("linux", cmds, nil))

	first := p.probe(Device{})
	if first.Name != "NVIDIA GeForce RTX 4090" || first.Backend != "cuda12" {
		t.Errorf("label = %+v, want RTX 4090/cuda12", first)
	}
	if first.MemoryModel != protocol.MemoryModelDiscrete {
		t.Errorf("memory model = %q, want discrete", first.MemoryModel)
	}
	if first.VRAMTotalMB != 24564 || first.VRAMFreeMB != 4100 {
		t.Errorf(
			"vram = %d/%d, want 24564/4100",
			first.VRAMTotalMB,
			first.VRAMFreeMB,
		)
	}

	cmds[nvidiaQuery] = "NVIDIA GeForce RTX 4090, 24564, 1200"
	second := p.probe(Device{})
	if second.VRAMFreeMB != 1200 {
		t.Errorf(
			"vram free = %d, want 1200 — VRAM is per-call",
			second.VRAMFreeMB,
		)
	}

	delete(cmds, nvidiaQuery)
	third := p.probe(Device{})
	if third.VRAMTotalMB != 0 || third.VRAMFreeMB != 0 {
		t.Errorf(
			"vram = %d/%d, want 0/0 after the tool vanished",
			third.VRAMTotalMB,
			third.VRAMFreeMB,
		)
	}
	if third.Name != "NVIDIA GeForce RTX 4090" || third.Backend != "cuda12" {
		t.Errorf("label = %+v, want the cached one — labels do not move", third)
	}
}

// TestNvidiaGarbageIgnored pins the parse guard: output that is not
// the expected csv line is a non-source, not a crash and not a
// guessed number.
func TestNvidiaGarbageIgnored(t *testing.T) {
	cmds := map[string]string{nvidiaQuery: "NVIDIA driver error"}
	p := newProbe(fakeSources("linux", cmds, nil))
	r := p.probe(Device{})
	if r.Backend != "cpu" || r.VRAMTotalMB != 0 {
		t.Errorf("probe = %+v, want the cpu floor on garbage", r)
	}
}

// TestAmdSysfs pins the amdgpu path: sysfs bytes convert to MiB,
// free is total minus used, and the label carries product_name
// when the kernel exposes it.
func TestAmdSysfs(t *testing.T) {
	files := map[string]string{
		"/sys/class/drm/card0/device/mem_info_vram_total": "26843545600",
		"/sys/class/drm/card0/device/mem_info_vram_used":  "5368709120",
		"/sys/class/drm/card0/device/product_name":        "AMD Radeon RX 7900 XTX\n",
	}
	p := newProbe(fakeSources("linux", nil, files))
	r := p.probe(Device{})
	if r.Backend != "vulkan" || r.Name != "AMD Radeon RX 7900 XTX" {
		t.Errorf("label = %+v, want the sysfs name over vulkan", r)
	}
	if r.VRAMTotalMB != 25600 || r.VRAMFreeMB != 20480 {
		t.Errorf(
			"vram = %d/%d, want 25600/20480 (bytes→MiB, total−used)",
			r.VRAMTotalMB,
			r.VRAMFreeMB,
		)
	}

	files["/sys/class/drm/card0/device/mem_info_vram_used"] = "not a number"
	if _, free := p.vram(); free != 0 {
		t.Errorf("vram free = %d, want 0 on a bad read", free)
	}
}

// TestVulkanNameNoVRAM pins the vulkaninfo path: the device name is
// labeled, and VRAM stays zero — Vulkan's memory heaps do not map
// onto the card's VRAM, and a value that needs guessing is not
// sent.
func TestVulkanNameNoVRAM(t *testing.T) {
	cmds := map[string]string{
		"vulkaninfo --summary": "Devices:\n========\nGPU0:\n\tapiVersion  = " +
			"1.3.204\n\tdeviceName  = \"AMD Radeon RX 7900 XTX (RADV)\"\n",
	}
	p := newProbe(fakeSources("linux", cmds, nil))
	r := p.probe(Device{})
	if r.Name != "AMD Radeon RX 7900 XTX (RADV)" || r.Backend != "vulkan" {
		t.Errorf("label = %+v, want the summary name over vulkan", r)
	}
	if r.VRAMTotalMB != 0 || r.VRAMFreeMB != 0 {
		t.Errorf(
			"vram = %d/%d, want 0/0 — heap layout is not card VRAM",
			r.VRAMTotalMB,
			r.VRAMFreeMB,
		)
	}
}

// TestSourcePreference pins the order the measure takes: the most
// specific honest source wins — nvidia-smi, then the amdgpu sysfs
// files, then vulkaninfo. Each phase gets its own probe: the label
// is measured once per instance.
func TestSourcePreference(t *testing.T) {
	newP := func(cmds, files map[string]string) *osProbe {
		return newProbe(fakeSources("linux", cmds, files))
	}

	// nvidia-smi wins over every other source.
	r := newP(
		map[string]string{
			nvidiaQuery:            "NVIDIA A, 100, 50",
			"vulkaninfo --summary": "deviceName = \"V\"",
		},
		map[string]string{
			"/sys/class/drm/card0/device/mem_info_vram_total": "2147483648",
			"/sys/class/drm/card0/device/mem_info_vram_used":  "0",
		},
	).probe(Device{})
	if r.Backend != "cuda12" || r.Name != "NVIDIA A" || r.VRAMTotalMB != 100 {
		t.Errorf("probe = %+v, want nvidia-smi first", r)
	}

	// Without nvidia-smi, the sysfs files label vulkan and feed VRAM.
	r = newP(
		map[string]string{"vulkaninfo --summary": "deviceName = \"V\""},
		map[string]string{
			"/sys/class/drm/card0/device/mem_info_vram_total": "2147483648",
			"/sys/class/drm/card0/device/mem_info_vram_used":  "536870912",
		},
	).probe(Device{})
	if r.Backend != "vulkan" || r.Name != "" || r.VRAMTotalMB != 2048 ||
		r.VRAMFreeMB != 1536 {
		t.Errorf(
			"probe = %+v, want sysfs second (vulkan, no name, its own vram)",
			r,
		)
	}

	// Without either, vulkaninfo labels the name; VRAM stays zero.
	r = newP(
		map[string]string{"vulkaninfo --summary": "deviceName = \"V\""},
		nil,
	).probe(Device{})
	if r.Backend != "vulkan" || r.Name != "V" || r.VRAMTotalMB != 0 {
		t.Errorf("probe = %+v, want vulkaninfo third", r)
	}
}

// TestDarwinUnifiedNeverGuesses pins the Apple path: platform shape
// says unified, system_profiler labels the device, and VRAM stays
// zero — the wired limit the unified fields mean (§3) has no public
// read, and whole-system free RAM is never sent.
func TestDarwinUnifiedNeverGuesses(t *testing.T) {
	cmds := map[string]string{
		"system_profiler SPDisplaysDataType -json": `{"SPDisplaysDataType":[` +
			`{"_items":[{"sppci_model":"Apple M2 Max"}]}]}`,
	}
	p := newProbe(fakeSources("darwin", cmds, nil))
	r := p.probe(Device{})
	if r.MemoryModel != protocol.MemoryModelUnified {
		t.Errorf("memory model = %q, want unified on Apple", r.MemoryModel)
	}
	if r.Backend != "metal" || r.Name != "Apple M2 Max" {
		t.Errorf("label = %+v, want the profiler's device over metal", r)
	}
	if r.VRAMTotalMB != 0 || r.VRAMFreeMB != 0 {
		t.Errorf(
			"vram = %d/%d, want 0/0 — the wired limit is not readable",
			r.VRAMTotalMB,
			r.VRAMFreeMB,
		)
	}
}

// TestDarwinWithoutProfilerStillUnified pins the platform-shape
// half alone: a mac whose profiler answers nothing still says
// unified (a unified node MUST send the field, §3), labeled cpu.
func TestDarwinWithoutProfilerStillUnified(t *testing.T) {
	p := newProbe(fakeSources("darwin", nil, nil))
	r := p.probe(Device{})
	if r.MemoryModel != protocol.MemoryModelUnified {
		t.Errorf(
			"memory model = %q, want unified from platform shape",
			r.MemoryModel,
		)
	}
	if r.Backend != "cpu" {
		t.Errorf("backend = %q, want cpu with no device found", r.Backend)
	}
}

// TestEngineDeviceOverridesLabel pins the merge rule: the engine's
// own report of what it runs on is the whole label — name and
// backend as it runs them, and the OS's VRAM not sent (measured on
// silicon the engine did not claim; the dev-only shape). The
// memory model stays the platform's.
func TestEngineDeviceOverridesLabel(t *testing.T) {
	cmds := map[string]string{
		nvidiaQuery: "NVIDIA GeForce RTX 4090, 24564, 4100",
	}
	p := newProbe(fakeSources("linux", cmds, nil))
	r := p.probe(Device{Name: "cpu", Backend: "cpu"})
	if r.Name != "cpu" || r.Backend != "cpu" {
		t.Errorf("label = %+v, want the engine's cpu device", r)
	}
	if r.VRAMTotalMB != 0 || r.VRAMFreeMB != 0 {
		t.Errorf(
			"vram = %d/%d, want 0/0 — the OS's numbers describe other hardware",
			r.VRAMTotalMB,
			r.VRAMFreeMB,
		)
	}
	if r.MemoryModel != protocol.MemoryModelDiscrete {
		t.Errorf("memory model = %q, want the platform's", r.MemoryModel)
	}
}

// TestEngineDeviceOnDarwinKeepsUnified pins that an engine device
// report does not un-decide the platform's memory model.
func TestEngineDeviceOnDarwinKeepsUnified(t *testing.T) {
	p := newProbe(fakeSources("darwin", nil, nil))
	r := p.probe(Device{Name: "cpu", Backend: "cpu"})
	if r.MemoryModel != protocol.MemoryModelUnified || r.Name != "cpu" ||
		r.Backend != "cpu" {
		t.Errorf("probe = %+v, want unified with the engine's device", r)
	}
}
