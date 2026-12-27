package main

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestAllowedPinsTheDriverSeam(t *testing.T) {
	cases := []struct {
		b    Backend
		name string
		want bool
	}{
		{CUDA12, "libcuda.so.1", true},
		{
			CUDA12,
			"libcublas.so.12",
			false,
		},
		{CUDA12, "libnvidia-ml.so.1", false},
		{Vulkan, "libvulkan.so.1", true},
		{
			Vulkan,
			"libLLVM-19.so.1",
			false,
		},
		{ROCm, "libhsa-runtime64.so.1", true},
		{ROCm, "libroc.so.1", false},
		{CPU, "libcuda.so.1", false},
		{CPU, "libc.so.6", false},
	}
	for _, c := range cases {
		if got := allowedHost(c.b, c.name); got != c.want {
			t.Errorf(
				"allowedHost(%s, %q) = %v, want %v",
				c.b,
				c.name,
				got,
				c.want,
			)
		}
	}
}

func TestForbiddenMemberPinsTheAntiShadowRule(t *testing.T) {
	cases := []struct {
		b    Backend
		name string
		want bool
	}{
		{
			CUDA12,
			"libcuda.so.1",
			true,
		},
		{CUDA12, "libcuda.so.1.890", false},
		{
			CUDA12,
			"libcudart.so.12",
			false,
		},
		{ROCm, "libhsa-runtime64.so.1", true},
		{
			Vulkan,
			"libvulkan.so.1",
			false,
		}, // the loader may ship (the ICD does not)
		{
			CPU,
			"libcuda.so.1",
			true,
		},
	}
	for _, c := range cases {
		if got := forbiddenMember(c.b, c.name); got != c.want {
			t.Errorf(
				"forbiddenMember(%s, %q) = %v, want %v",
				c.b,
				c.name,
				got,
				c.want,
			)
		}
	}
}

func TestCheckFailsAShippedDriverBundle(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skipf(
			"the fixture plants a linux ELF (running %s/%s)",
			runtime.GOOS,
			runtime.GOARCH,
		)
	}
	dir := t.TempDir()
	for _, sub := range []string{"bin", "lib"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(
		filepath.Join(dir, "bin", "llama-server"),
		[]byte("stub"),
		0o755,
	); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(
		filepath.Join(dir, "bin", "llama-server-run"),
		[]byte("#!/bin/sh\nexit 0\n"),
		0o755,
	); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"libc.so.6", "ld-linux-x86-64.so.2"} {
		if err := os.WriteFile(
			filepath.Join(dir, "lib", n),
			[]byte("stub"),
			0o644,
		); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(
		filepath.Join(dir, "lib", "libcuda.so.1"),
		[]byte("stub"),
		0o644,
	); err != nil {
		t.Fatal(err)
	}
	vs := check(dir, CUDA12)
	if len(vs) == 0 {
		t.Fatal("a bundle shipping libcuda.so.1 passed the cuda12 audit")
	}
}

func TestCheckOnARealBundle(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skipf(
			"the fixture plants a linux ELF (running %s/%s)",
			runtime.GOOS,
			runtime.GOARCH,
		)
	}
	stage := func(t *testing.T) string {
		t.Helper()
		dir := t.TempDir()
		for _, sub := range []string{"bin", "lib"} {
			if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		return dir
	}
	body, err := os.ReadFile(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	needed, err := readNeeded(os.Args[0])
	if err != nil || len(needed) == 0 {
		t.Skipf("the test binary carries no DT_NEEDED to audit (%v)", err)
	}
	// The layout pins the audit's layoutPins demands: the loader
	// and libc. DT_NEEDED never carries the loader — it is the PT_INTERP
	// interpreter, not a NEEDED entry — so the fixture stages it the way
	// a real bundle ships it, beside the needed stubs. Without this a
	// dynamically linked test binary (every -race run) stages a bundle
	// with no loader and the satisfied case fails the audit it is meant
	// to pass.
	pins := []string{"ld-linux-x86-64.so.2", "libc.so.6"}
	pinned := map[string]bool{pins[0]: true, pins[1]: true}
	// The unmet subtest removes one NEEDED name below, and that name
	// must not be a pin: removing a pin fails layoutPins instead of the
	// DT_NEEDED resolution the subtest exists to cover, and which of
	// the needed names comes first is a toolchain fact that can drift.
	unmet := ""
	for _, n := range needed {
		if !pinned[n] {
			unmet = n
			break
		}
	}

	t.Run("unmet needs fail", func(t *testing.T) {
		if unmet == "" {
			t.Skipf("every DT_NEEDED of this binary is a layout pin (%v)",
				needed)
		}
		dir := stage(t)
		if err := os.WriteFile(
			filepath.Join(dir, "bin", "llama-server"),
			body,
			0o755,
		); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(
			filepath.Join(dir, "bin", "llama-server-run"),
			[]byte("#!/bin/sh\nexit 0\n"),
			0o755,
		); err != nil {
			t.Fatal(err)
		}
		for _, n := range append(needed, pins...) {
			if err := os.WriteFile(
				filepath.Join(dir, "lib", n),
				[]byte("stub"),
				0o644,
			); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Remove(filepath.Join(dir, "lib", unmet)); err != nil {
			t.Fatal(err)
		}
		vs := check(dir, CPU)
		if len(vs) == 0 {
			t.Fatalf("unmet %q passed the audit", unmet)
		}
	})

	t.Run("satisfied needs pass", func(t *testing.T) {
		dir := stage(t)
		if err := os.WriteFile(
			filepath.Join(dir, "bin", "llama-server"),
			body,
			0o755,
		); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(
			filepath.Join(dir, "bin", "llama-server-run"),
			[]byte("#!/bin/sh\nexit 0\n"),
			0o755,
		); err != nil {
			t.Fatal(err)
		}
		for _, n := range append(needed, pins...) {
			if err := os.WriteFile(
				filepath.Join(dir, "lib", n),
				[]byte("stub"),
				0o644,
			); err != nil {
				t.Fatal(err)
			}
		}
		if vs := check(dir, CPU); len(vs) != 0 {
			t.Errorf("a fully resolved bundle failed: %v", vs)
		}
	})

	t.Run("layout pins fail a shapeless bundle", func(t *testing.T) {
		for _, drop := range []string{
			"bin/llama-server",
			"bin/llama-server-run",
			"lib/ld-linux-x86-64.so.2",
			"lib/libc.so.6",
		} {
			dir := stage(t)
			if err := os.WriteFile(
				filepath.Join(dir, "bin", "llama-server"),
				body,
				0o755,
			); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(
				filepath.Join(dir, "bin", "llama-server-run"),
				[]byte("#!/bin/sh\nexit 0\n"),
				0o755,
			); err != nil {
				t.Fatal(err)
			}
			for _, n := range append(needed, pins...) {
				if err := os.WriteFile(
					filepath.Join(dir, "lib", n),
					[]byte("stub"),
					0o644,
				); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Remove(filepath.Join(dir, drop)); err != nil {
				t.Fatal(err)
			}
			if vs := check(dir, CPU); len(vs) == 0 {
				t.Errorf("dropping %s passed the audit", drop)
			}
		}
	})
}
