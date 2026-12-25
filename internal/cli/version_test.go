package cli_test

import (
	"strings"
	"testing"

	"github.com/XertroV/vecnet/internal/buildinfo"
)

// The binary answers as the npm wrapper and vecnet-hub do, without a config.
func TestVersion(t *testing.T) {
	old := buildinfo.Version
	buildinfo.Version = "1.2.3"
	t.Cleanup(func() { buildinfo.Version = old })
	for _, arg := range []string{"--version", "version"} {
		if code, out, errs := newUser(t).run(arg); code != 0 || out != "vecnet 1.2.3\n" || errs != "" {
			t.Errorf("vecnet %s: exit %d %q %q", arg, code, out, errs)
		}
		if code, out, _ := newUser(t).run(arg, "extra"); code != 1 || out != "" {
			t.Errorf("vecnet %s extra: exit %d %q", arg, code, out)
		}
	}
	// After "--" it is text, not a flag.
	if code, out, _ := newUser(t).run("--", "--version"); code != 1 || out != "" {
		t.Errorf("vecnet -- --version: exit %d %q", code, out)
	}
	if _, out, _ := newUser(t).run("help"); !strings.Contains(out, "\n  --version ") {
		t.Error("help does not list --version")
	}
}
