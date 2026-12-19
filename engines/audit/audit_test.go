package main

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// TestAllowedPinsTheDriverSeam is the allowlist's table: the names a
// shipped ELF may resolve against the host, per backend. libcuda is
// the cuda seam (libggml-cuda links the driver API directly),
// libvulkan the vulkan one, libhsa-* the deferred rocm one — and a
// name outside the backend's list must never pass.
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
		}, // the runtime ships; the driver does not
		{CUDA12, "libnvidia-ml.so.1", false},
		{Vulkan, "libvulkan.so.1", true},
		{
			Vulkan,
			"libLLVM-19.so.1",
			false,
		}, // the ICD's pulls are runtime dlopens, never DT_NEEDED
		{ROCm, "libhsa-runtime64.so.1", true},
		{ROCm, "libroc.so.1", false},
		{CPU, "libcuda.so.1", false}, // the portable floor allows nothing
		{CPU, "libc.so.6", false},    // libc ships in the bundle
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

// TestForbiddenMemberPinsTheAntiShadowRule is the other direction of
// the allowlist: a driver library must never SHIP. libcuda in a
// cuda12 bundle would shadow the host's and break the driver seam;
// libvulkan is the documented exception (the bundle ships the
// loader); a name off every list is uninteresting here.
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
		}, // the exact SONAME the seam names
		{CUDA12, "libcuda.so.1.890", false}, // an exact entry matches exactly
		{
			CUDA12,
			"libcudart.so.12",
			false,
		}, // the runtime is the bundle's to carry
		{ROCm, "libhsa-runtime64.so.1", true}, // the rocm glob family
		{
			Vulkan,
			"libvulkan.so.1",
			false,
		}, // the loader may ship (the ICD does not)
		{
			CPU,
			"libcuda.so.1",
			true,
		}, // the rule is global: no bundle carries a driver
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

// TestCheckFailsAShippedDriverBundle pins the anti-shadow rule end to
// end: a bundle whose lib/ carries libcuda.so.1 fails the cuda12
// audit even though every DT_NEEDED resolves — resolution never
// blesses a member the backend must not carry.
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

// TestCheckOnARealBundle drives the whole check against a bundle
// whose engine stand-in is the test binary — a real ELF with real
// DT_NEEDED entries. Unmet, it must fail; satisfied with stubs, it
// must pass; and the layout pins must fail a bundle missing the
// loader, libc, or the wrapper.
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

	t.Run("unmet needs fail", func(t *testing.T) {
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
		for _, n := range needed { // loader, libc, the rest of the layout
			if err := os.WriteFile(
				filepath.Join(dir, "lib", n),
				[]byte("stub"),
				0o644,
			); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Remove(filepath.Join(dir, "lib", needed[0])); err != nil {
			t.Fatal(err)
		}
		vs := check(dir, CPU)
		if len(vs) == 0 {
			t.Fatalf("unmet %q passed the audit", needed[0])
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
		for _, n := range needed {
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
			for _, n := range append(needed, "ld-linux-x86-64.so.2") {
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
