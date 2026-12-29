package localapi

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPathsFor(t *testing.T) {
	got, err := PathsFor("/home/u")
	if err != nil {
		t.Fatal(err)
	}
	want := Paths{
		Home:        "/home/u",
		Dir:         "/home/u/.local/share/vecnet/local",
		DB:          "/home/u/.local/share/vecnet/local/hub.db",
		Socket:      "/home/u/.local/share/vecnet/local/hub.sock",
		Lock:        "/home/u/.local/share/vecnet/local/hub.lock",
		Credential:  "/home/u/.local/share/vecnet/local/credential",
		Install:     "/home/u/.local/share/vecnet/local/install.json",
		InstallLock: "/home/u/.local/share/vecnet/local.lock",
		Update:      "/home/u/.local/share/vecnet/local/update.json",
		Host:        "/home/u/.local/share/vecnet/local/host.json",
		Waiters:     "/home/u/.local/share/vecnet/local/waiters",
		Config:      "/home/u/.config/vecnet/local.toml",
		Unit:        "/home/u/.config/systemd/user/vecnet-local.service",
	}
	if got != want {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}

	longest := "/" + strings.Repeat("h", 71)
	if got, err := PathsFor(longest); err != nil || len(got.Socket) != 107 {
		t.Errorf("a home of 72 bytes: socket of %d bytes, %v", len(got.Socket), err)
	}
	for _, home := range []string{longest + "h", "home/u", ""} {
		if got, err := PathsFor(home); err == nil || got != (Paths{}) {
			t.Errorf("home %q: %+v, %v", home, got, err)
		}
	}
}

func TestReadHost(t *testing.T) {
	p := Paths{Host: filepath.Join(t.TempDir(), "host.json")}
	if f, err := p.ReadHost(); !errors.Is(err, fs.ErrNotExist) || f != (HostFile{}) {
		t.Fatalf("no file: %+v, %v", f, err)
	}
	for text, want := range map[string]HostFile{
		`{"hub_url":"https://hub.example","host_id":"host_1","secret":"vn_host_x","later":1}`: {"https://hub.example", "host_1", "vn_host_x"},

		`{"host_id":"host_1","secret":"vn_host_x"}`:                                 {},
		`{"hub_url":"https://hub.example","secret":"vn_host_x"}`:                    {},
		`{"hub_url":"https://hub.example","host_id":"host_1"}`:                      {},
		`{"hub_url":"https://hub.example","host_id":["vn_host_x"],"secret":"vn_x"}`: {},
		`{"hub_url":"https://hub.example","host_id":"host_1","secret":"vn_host_x`:   {},
		"vn_host_x": {}, "null": {}, "": {},
	} {
		if err := os.WriteFile(p.Host, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		f, err := p.ReadHost()
		if f != want || (err == nil) != (want != HostFile{}) || err != nil && err != ErrHostFile {
			t.Errorf("%s: %+v, %v", text, f, err)
		}
	}
}
