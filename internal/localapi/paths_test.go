package localapi

import (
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
