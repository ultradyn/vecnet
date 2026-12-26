package cli

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/XertroV/vecnet/internal/platform"
)

// The managed launcher file is replaced only while it is what the repair read.
func TestLauncherRenameIfAsksCheck(t *testing.T) {
	edited := errors.New("edited")
	for name, tc := range map[string]struct {
		answers []error // of the check, the last one from then on
		want    error
	}{
		"unchanged":             {[]error{nil}, nil},
		"edited":                {[]error{edited}, edited},
		"changing, then not":    {[]error{platform.ErrChanging, platform.ErrChanging, nil}, nil},
		"changing, then edited": {[]error{platform.ErrChanging, edited}, edited},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			for _, file := range []string{"next", "target"} {
				if err := os.WriteFile(filepath.Join(dir, file), []byte(file), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			raw, err := os.OpenRoot(dir)
			if err != nil {
				t.Fatal(err)
			}
			root := &launcherRoot{Root: raw}
			defer root.Close()
			asked := 0
			err = root.RenameIf("next", "target", func() error {
				asked++
				return tc.answers[min(asked, len(tc.answers))-1]
			})
			if !errors.Is(err, tc.want) || asked < len(tc.answers) {
				t.Fatalf("asked %d times: %v, want %v", asked, err, tc.want)
			}
			want := "target"
			if tc.want == nil {
				want = "next"
			}
			if got := string(launcherTestRead(t, filepath.Join(dir, "target"))); got != want {
				t.Fatalf("the file holds %q, want %q", got, want)
			}
		})
	}
}

// systemd takes $$ in the path of a program as two dollars, and finds no program.
func TestLauncherUnitKeepsADollarInTheNodePath(t *testing.T) {
	template := launcherTestRead(t, "../../connectors/launcher/systemd/vecnet-launcher-profile.service.in")
	unit, err := launcherUnit(template, launcherInstall{Node: "/opt/$node/node", Entry: "/data/$x/main.ts", VecnetBin: "/opt/$bin/vecnet"}, "/etc/$c/config.json", "/etc/$c/config.toml", "/home/a", "/usr/bin")
	if err != nil {
		t.Fatal(err)
	}
	want := `ExecStart="/opt/$node/node" --disable-warning=ExperimentalWarning "/data/$$x/main.ts" run --config "/etc/$$c/config.json"`
	if !strings.Contains(unit, want+"\n") {
		t.Fatalf("want %s in\n%s", want, unit)
	}
}

func TestLauncherSetupSaysWhyItRefusesTheACPCommand(t *testing.T) {
	f := newLauncherFixture(t, "launcher")
	dir := filepath.Join(t.TempDir(), "agent")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	agent := filepath.Join(dir, "agent-acp")
	if err := os.WriteFile(agent, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	launcherTestChmod(t, dir, 0o775)
	args := append(append([]string{}, f.setup[:len(f.setup)-2]...), "--backend", "acp", "--acp-command", agent)
	if code, _, errs := f.run(t, args...); code == 0 || !strings.Contains(errs, "--acp-command") || !strings.Contains(errs, "chmod go-w '"+dir+"'") {
		t.Fatalf("%d %s", code, errs)
	}
	launcherTestChmod(t, dir, 0o755)
	if code, _, errs := f.run(t, args...); code != 0 {
		t.Fatalf("after the chmod: %s", errs)
	}
}
