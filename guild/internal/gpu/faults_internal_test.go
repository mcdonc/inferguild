package gpu

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseNvidiaFaults(t *testing.T) {
	// A line that is not three fields.
	if _, _, _, ok := parseNvidia("only one field"); ok {
		t.Fatal("one field parsed")
	}
	// A non-numeric field.
	if _, _, _, ok := parseNvidia("GPU,notanumber,100"); ok {
		t.Fatal("non-numeric parsed")
	}
	// A negative field.
	if _, _, _, ok := parseNvidia("GPU,100,-5"); ok {
		t.Fatal("negative parsed")
	}
	// An empty name.
	if _, _, _, ok := parseNvidia(",100,50"); ok {
		t.Fatal("empty name parsed")
	}
}

func TestVulkanNameFaults(t *testing.T) {
	// The run fails.
	if got := vulkanName(func(string, ...string) (string, error) {
		return "", errors.New("no vulkaninfo")
	}); got != "" {
		t.Fatalf("failed run: %q", got)
	}
	// The summary carries no deviceName.
	if got := vulkanName(func(string, ...string) (string, error) {
		return "Devices:\n========\nGPU0:\n\tapiVersion = 1.3\n", nil
	}); got != "" {
		t.Fatalf("no device: %q", got)
	}
}

func TestDarwinNameFaults(t *testing.T) {
	fail := func(string, ...string) (string, error) {
		return "", errors.New("no profiler")
	}
	if got := darwinName(fail); got != "" {
		t.Fatalf("failed run: %q", got)
	}
	// The profiler's answer is not JSON.
	if got := darwinName(func(string, ...string) (string, error) {
		return "not json", nil
	}); got != "" {
		t.Fatalf("garbage json: %q", got)
	}
	// An item with a name but no model.
	if got := darwinName(func(string, ...string) (string, error) {
		return `{"SPDisplaysDataType":[{"_items":[{"_name":"GPU"}]}]}`,
			nil
	}); got != "GPU" {
		t.Fatalf("name fallback: %q", got)
	}
	// Items with neither.
	if got := darwinName(func(string, ...string) (string, error) {
		return `{"SPDisplaysDataType":[{"_items":[{}]}]}`, nil
	}); got != "" {
		t.Fatalf("empty items: %q", got)
	}
}

func TestExecRunSuccess(t *testing.T) {
	out, err := execRun("echo", "hello")
	if err != nil || !strings.Contains(out, "hello") {
		t.Fatalf("echo: %q %v", out, err)
	}
	if _, err := execRun("definitely-not-a-command-xyz"); err == nil {
		t.Fatal("missing command ran")
	}
}

// The nvidia source answers detection, then stops answering: the
// VRAM query reads as zero, not as stale numbers.
func TestNvidiaQueryStopsAnswering(t *testing.T) {
	calls := 0
	p := &osProbe{src: sources{goos: "linux", run: func(
		name string, args ...string) (string, error) {
		calls++
		if calls == 1 {
			return "NVIDIA GeForce RTX 4090, 24564, 20000", nil
		}
		return "", errors.New("nvidia-smi wedged")
	}}}
	p.measure()
	if p.label.Name == "" || p.label.Backend != "cuda12" {
		t.Fatalf("detection: %+v", p.label)
	}
	if total, free := p.vram(); total != 0 || free != 0 {
		t.Fatalf("vram after wedge: %d/%d", total, free)
	}
}

// The sysfs total file exists but is not a number: the card is not
// a source, and the walk continues.
func TestAmdSysfsGarbageTotal(t *testing.T) {
	files := map[string]string{
		"/sys/class/drm/card0/device/mem_info_vram_total": "not a number",
	}
	p := &osProbe{src: sources{goos: "linux", run: func(
		name string, args ...string) (string, error) {
		return "", errors.New("no tools")
	}, readFile: func(name string) (string, error) {
		if out, ok := files[name]; ok {
			return out, nil
		}
		return "", errors.New("no such file")
	}}}
	p.measure()
	if p.label.Backend != "cpu" {
		t.Fatalf("garbage total became a source: %+v", p.label)
	}
}

// The sysfs card answers detection, then its files vanish: the
// VRAM query reads as zero.
func TestAmdSysfsFilesVanish(t *testing.T) {
	files := map[string]string{
		"/sys/class/drm/card0/device/mem_info_vram_total": "26843545600",
		"/sys/class/drm/card0/device/mem_info_vram_used":  "5368709120",
		"/sys/class/drm/card0/device/product_name":        "AMD Radeon RX 7900 XTX",
	}
	gone := false
	p := &osProbe{src: sources{goos: "linux", run: func(
		name string, args ...string) (string, error) {
		return "", errors.New("no tools")
	}, readFile: func(name string) (string, error) {
		if gone {
			return "", errors.New("no such file")
		}
		if out, ok := files[name]; ok {
			return out, nil
		}
		return "", errors.New("no such file")
	}}}
	p.measure()
	gone = true
	if total, free := p.vram(); total != 0 || free != 0 {
		t.Fatalf("vram after vanish: %d/%d", total, free)
	}
}

// The nvidia source answers detection, then answers garbage: the
// query's parse fails and reads as zero.
func TestNvidiaQueryGarbage(t *testing.T) {
	calls := 0
	p := &osProbe{src: sources{goos: "linux", run: func(
		name string, args ...string) (string, error) {
		calls++
		if calls == 1 {
			return "NVIDIA GeForce RTX 4090, 24564, 20000", nil
		}
		return "NVIDIA driver error", nil
	}}}
	p.measure()
	if p.label.Name == "" || p.label.Backend != "cuda12" {
		t.Fatalf("detection: %+v", p.label)
	}
	if total, free := p.vram(); total != 0 || free != 0 {
		t.Fatalf("vram after garbage: %d/%d", total, free)
	}
}

// osReadFile against a real file: the success shape the probe's
// source reads through, and the error a missing file answers. The
// probe itself runs against whatever the machine holds, so these
// direct calls are what keep both shapes covered everywhere.
func TestOsReadFileShapes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mem_info_vram_total")
	if err := os.WriteFile(path, []byte("26843545600"), 0600); err != nil {
		t.Fatal(err)
	}
	got, err := osReadFile(path)
	if err != nil || got != "26843545600" {
		t.Fatalf("osReadFile = %q, %v", got, err)
	}
	if _, err := osReadFile("/nonexistent-gpu-node"); err == nil {
		t.Error("missing node read succeeded")
	}
}
