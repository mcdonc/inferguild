// Package gpu labels the node's GPU for the capacity advertisement
// (PROTOCOL.md §3): name, backend, memory model, and the VRAM
// fields. Labeling answers "what hardware is this" — never the
// routing signal (§3: the routing signal is the self-benchmark and
// the engine's own slot reporting; driver queries are for choosing
// the bundle at install). The rules this package holds:
//
//   - The engine's own device report wins for name and backend
//     where it offers one (the mock engine reports a cpu device;
//     real llama-server offers no report yet). When the engine
//     claims its hardware, the OS's VRAM numbers are not sent —
//     they were measured on silicon the engine did not claim —
//     and the OS probe labels only where the engine is silent.
//   - The memory model comes from platform shape: unified on Apple
//     (§3: the OS grants the GPU a share of system memory),
//     discrete elsewhere. A unified node always sends the field.
//   - VRAM fields are sent only where a source measures them
//     honestly. An unknown is zero, never a guess, and a source
//     that stops answering reads as zero again — absent beats
//     stale. Whole-system free RAM is never reported: this package
//     offers no way to read it. On the unified path the fields mean
//     the OS-granted wired limit and its headroom (the macOS
//     memorystatus shape), which no public interface exposes — so
//     the production path reports zeros there until one does, and
//     the semantics are pinned by injected probes instead.
package gpu

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mcdonc/inferguild/protocol"
)

// Device is what an engine reported about itself: the hardware it
// actually runs on. Engines that offer no report (real llama-server
// today) decode as the zero value, which leaves the OS probe to
// label.
type Device struct {
	Name    string
	Backend string
}

// Probe builds one advertisement's gpu object (§3) from the
// engine's device report. Injected per the house pattern: main
// installs OS, tests install fixed reports — a probe reporting
// "unified" with the wired limit and its headroom pins the unified
// semantics on any platform.
type Probe func(dev Device) protocol.GPUReport

// OS is the production probe. The static labeling (name, backend,
// memory model) is measured once and cached — system_profiler takes
// seconds and a label does not move while the beadle runs — and
// VRAM is re-read per call where a per-call source exists
// (nvidia-smi, the amdgpu sysfs files), so a frame never repeats a
// stale "free" number.
func OS(dev Device) protocol.GPUReport {
	return osInstance.probe(dev)
}

// osInstance is the production labeling: exec and the filesystem
// over this process's platform.
var osInstance = newProbe(sources{
	goos:     runtime.GOOS,
	run:      execRun,
	readFile: osReadFile,
})

// commandTimeout bounds one labeling command: a wedged tool must
// not hold the dialer's capacity goroutine hostage.
const commandTimeout = 2 * time.Second

// sources are what an OS probe may consult — injected so tests pin
// the parsing without the hardware.
type sources struct {
	goos     string
	run      func(name string, args ...string) (string, error)
	readFile func(name string) (string, error)
}

// execRun runs one command and returns its stdout, bounded by
// commandTimeout.
func execRun(name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), commandTimeout)
	defer cancel()
	var out bytes.Buffer
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return "", err
	}
	return out.String(), nil
}

// osReadFile reads one file as a string.
func osReadFile(name string) (string, error) {
	b, err := os.ReadFile(name)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// osProbe is one labeling instance: the static half measured once
// (name, backend, memory model — a label does not move while the
// beadle runs) and the per-call VRAM source where one exists. The
// engine's device report overrides name and backend per call: the
// engine's truth about what it runs on is fresher than any label.
type osProbe struct {
	src   sources
	once  sync.Once
	label protocol.GPUReport
	vram  func() (total, free int) // per-call source; nil = none
}

// newProbe builds a probe over the given sources.
func newProbe(src sources) *osProbe {
	return &osProbe{src: src}
}

// probe merges the cached OS label, the engine's device report,
// and the per-call VRAM source into one §3 gpu object. When the
// engine reports a device, that report is the whole label: name
// and backend as the engine runs them, VRAM zero — the OS's
// numbers were measured on silicon the engine did not claim, and
// an unknown is zero, never a guess.
func (p *osProbe) probe(dev Device) protocol.GPUReport {
	p.once.Do(p.measure)
	r := p.label
	if dev.Name != "" || dev.Backend != "" {
		// The engine claimed its hardware: its report wins, and the
		// OS's VRAM (silicon the engine did not claim) is not sent.
		r.Name, r.Backend = dev.Name, dev.Backend
		r.VRAMTotalMB, r.VRAMFreeMB = 0, 0
		return r
	}
	if p.vram != nil {
		// A source that stops answering reads as zero — absent
		// beats stale for a "free" field.
		r.VRAMTotalMB, r.VRAMFreeMB = p.vram()
	}
	return r
}

// measure derives the static label once. The memory model is
// platform shape (§3: unified on Apple, discrete elsewhere); the
// name and backend come from the light probes, in preference
// order: nvidia-smi (the CUDA bundle's own tool), the amdgpu sysfs
// files, vulkaninfo --summary, system_profiler on Apple. All are
// labeling only.
func (p *osProbe) measure() {
	p.label = protocol.GPUReport{
		Backend:     "cpu",
		MemoryModel: protocol.MemoryModelDiscrete,
	}
	if p.src.goos == "darwin" {
		p.label.MemoryModel = protocol.MemoryModelUnified
		if name := darwinName(p.src.run); name != "" {
			p.label.Name, p.label.Backend = name, "metal"
		}
		return
	}
	if name, vram, ok := p.nvidia(); ok {
		p.label.Name, p.label.Backend = name, "cuda12"
		p.vram = vram
		return
	}
	if name, vram, ok := p.amdSysfs(); ok {
		p.label.Name, p.label.Backend = name, "vulkan"
		p.vram = vram
		return
	}
	if name := vulkanName(p.src.run); name != "" {
		p.label.Name, p.label.Backend = name, "vulkan"
	}
	// No source answered: cpu with zeros — the engine is a CPU
	// engine or the tools are absent, and an unknown stays zero.
}

// nvidia queries nvidia-smi for the label and installs VRAM as a
// per-call source. ok is false when the tool is absent or answers
// nothing usable.
func (p *osProbe) nvidia() (name string, vram func() (int, int), ok bool) {
	out, err := p.src.run(
		"nvidia-smi",
		"--query-gpu=name,memory.total,memory.free",
		"--format=csv,noheader,nounits",
	)
	if err != nil {
		return "", nil, false
	}
	name, _, _, parsed := parseNvidia(out)
	if !parsed {
		return "", nil, false
	}
	query := func() (int, int) {
		out, err := p.src.run(
			"nvidia-smi",
			"--query-gpu=name,memory.total,memory.free",
			"--format=csv,noheader,nounits",
		)
		if err != nil {
			return 0, 0
		}
		_, total, free, ok := parseNvidia(out)
		if !ok {
			return 0, 0
		}
		return total, free
	}
	return name, query, true
}

// parseNvidia parses one csv line of nvidia-smi's query output
// ("NVIDIA GeForce RTX 4090, 24564, 4100" — name, MiB total, MiB
// free).
func parseNvidia(out string) (name string, total, free int, ok bool) {
	line := strings.TrimSpace(strings.SplitN(out, "\n", 2)[0])
	fields := strings.Split(line, ",")
	if len(fields) != 3 {
		return "", 0, 0, false
	}
	name = strings.TrimSpace(fields[0])
	total, errT := strconv.Atoi(strings.TrimSpace(fields[1]))
	free, errF := strconv.Atoi(strings.TrimSpace(fields[2]))
	if name == "" || errT != nil || errF != nil || total < 0 || free < 0 {
		return "", 0, 0, false
	}
	return name, total, free, true
}

// amdSysfs reads the amdgpu VRAM sysfs files (bytes; DESIGN's
// vendor matrix — kernel-maintained, no ROCm needed) and installs
// VRAM as a per-call source. The device name comes from
// product_name where the kernel exposes it. ok is false when no
// card exposes the files.
func (p *osProbe) amdSysfs() (name string, vram func() (int, int), ok bool) {
	for i := 0; i < 8; i++ {
		dir := "/sys/class/drm/card" + strconv.Itoa(i) + "/device"
		total, err := p.src.readFile(dir + "/mem_info_vram_total")
		if err != nil {
			continue
		}
		// The file exists; only a readable number makes it a source.
		if _, err := strconv.ParseInt(strings.TrimSpace(total), 10, 64); err != nil {
			continue
		}
		name, _ = p.src.readFile(dir + "/product_name")
		name = strings.TrimSpace(name)
		query := func() (int, int) {
			totalB, errT := p.src.readFile(dir + "/mem_info_vram_total")
			usedB, errU := p.src.readFile(dir + "/mem_info_vram_used")
			if errT != nil || errU != nil {
				return 0, 0
			}
			t, eT := strconv.ParseInt(strings.TrimSpace(totalB), 10, 64)
			u, eU := strconv.ParseInt(strings.TrimSpace(usedB), 10, 64)
			if eT != nil || eU != nil || t < 0 || u < 0 || u > t {
				return 0, 0
			}
			return int(t / (1 << 20)), int((t - u) / (1 << 20))
		}
		return name, query, true
	}
	return "", nil, false
}

// vulkanName reads the first deviceName out of `vulkaninfo
// --summary`. VRAM from Vulkan's memory heaps is not parsed: the
// heap layout does not map honestly onto the card's VRAM, so the
// fields stay zero rather than guess.
func vulkanName(run func(name string, args ...string) (string, error)) string {
	out, err := run("vulkaninfo", "--summary")
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "deviceName") {
			continue
		}
		value := strings.TrimSpace(strings.TrimPrefix(line, "deviceName"))
		value = strings.TrimSpace(strings.TrimPrefix(value, "="))
		return strings.Trim(value, `"`)
	}
	return ""
}

// darwinName reads the first display device's model out of
// `system_profiler SPDisplaysDataType -json`. The wired limit the
// unified fields would need is not exposed by any public interface,
// so Apple reports the label and leaves VRAM at zero (§3: zeros,
// never whole-system RAM).
func darwinName(run func(name string, args ...string) (string, error)) string {
	out, err := run("system_profiler", "SPDisplaysDataType", "-json")
	if err != nil {
		return ""
	}
	var doc struct {
		SPDisplaysDataType []struct {
			Items []struct {
				Model string `json:"sppci_model"`
				Name  string `json:"_name"`
			} `json:"_items"`
		} `json:"SPDisplaysDataType"`
	}
	if json.Unmarshal([]byte(out), &doc) != nil {
		return ""
	}
	for _, d := range doc.SPDisplaysDataType {
		for _, item := range d.Items {
			if item.Model != "" {
				return item.Model
			}
			if item.Name != "" {
				return item.Name
			}
		}
	}
	return ""
}
