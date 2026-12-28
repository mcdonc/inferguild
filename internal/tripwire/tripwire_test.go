// The engine-host rule's own tests (#123): the local-address
// classification, the URL-to-host split, and the overlay's
// exception contract.
package tripwire

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLocalHost(t *testing.T) {
	cases := []struct {
		host  string
		class string
	}{
		{"127.0.0.1", "loopback"},
		{"127.8.8.8", "loopback"},
		{"::1", "loopback"},
		{"localhost", "loopback"},
		{"LOCALHOST", "loopback"},
		{"0.0.0.0", "this host"},
		{"10.0.0.5", "private"},
		{"192.168.1.10", "private"},
		{"172.16.4.4", "private"},
		{"169.254.10.10", "private"},
		{"fd00::5", "private"},
		{"fe80::1", "private"},
	}
	for _, c := range cases {
		ok, class := LocalHost(c.host)
		if !ok || class != c.class {
			t.Errorf("LocalHost(%q) = (%v, %q), want (true, %q)",
				c.host, ok, class, c.class)
		}
	}
}

func TestRemoteHostRefuses(t *testing.T) {
	for _, host := range []string{
		"8.8.8.8", "api.openai.com", "92.252.100.5", "example.com",
		"2606:4700::1111", "gpu.friend.example",
	} {
		if ok, _ := LocalHost(host); ok {
			t.Errorf("LocalHost(%q) = true — a remote endpoint is not local",
				host)
		}
	}
}

func TestHostOf(t *testing.T) {
	cases := []struct {
		engineURL string
		want      string
		ok        bool
	}{
		{"http://127.0.0.1:8098", "127.0.0.1", true},
		{"https://api.openai.com/v1", "api.openai.com", true},
		{"API.OPENAI.COM", "api.openai.com", true},
		{"http://[::1]:8080", "::1", true},
		{"", "", false},
	}
	for _, c := range cases {
		host, ok := HostOf(c.engineURL)
		if ok != c.ok || host != c.want {
			t.Errorf("HostOf(%q) = (%q, %v), want (%q, %v)",
				c.engineURL, host, ok, c.want, c.ok)
		}
	}
}

func TestLoadOverlayExtends(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hosts.json")
	if err := os.WriteFile(path, []byte(
		`{"engine_host_exceptions": ["10.1.2.3"]}`,
	), 0o644); err != nil {
		t.Fatal(err)
	}
	l := Default()
	if err := l.LoadOverlay(path); err != nil {
		t.Fatalf("LoadOverlay: %v", err)
	}
	if !l.AllowHost("10.1.2.3") {
		t.Error("the overlay's host exception did not join the list")
	}

	if l.AllowHost("api.openai.com") {
		t.Error("an unexcepted remote host is allowed")
	}

	if err := os.WriteFile(path, []byte(
		`{"model_families": ["newvendor-*"]}`,
	), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := (Default()).LoadOverlay(path); err == nil {
		t.Error("LoadOverlay accepted an unknown key")
	}
}

func TestLoadOverlayRefusesGarbage(t *testing.T) {
	dir := t.TempDir()
	cases := []struct {
		name, body string
	}{
		{"not json", `{`},
		{"empty host", `{"engine_host_exceptions": [""]}`},
		{"host with scheme", `{"engine_host_exceptions": ["https://10.0.0.5"]}`},
	}
	for _, c := range cases {
		path := filepath.Join(dir, "hosts.json")
		if err := os.WriteFile(path, []byte(c.body), 0o644); err != nil {
			t.Fatal(err)
		}
		l := Default()
		if err := l.LoadOverlay(path); err == nil {
			t.Errorf("%s: LoadOverlay accepted a bad overlay", c.name)
		}
	}
}

func TestLoadOverlayRefusesMissingFile(t *testing.T) {
	l := Default()
	absent := filepath.Join(t.TempDir(), "absent.json")
	if err := l.LoadOverlay(absent); err == nil {
		t.Error("LoadOverlay accepted an absent file")
	}
}

func TestLocalHostAcceptsAUniqueLocalAddress(t *testing.T) {
	for _, host := range []string{"fd00::1", "fc00::2"} {
		ok, why := LocalHost(host)
		if !ok || why != "private" {
			t.Errorf("LocalHost(%s) = %v, %q; want private", host, ok, why)
		}
	}
}

func TestHostOfRefusesABrokenURL(t *testing.T) {
	if _, ok := HostOf("http://[::1"); ok {
		t.Fatal("a broken URL answered a host")
	}
}
