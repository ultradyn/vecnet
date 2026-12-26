//go:build windows

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// The written extension runs in the project, where Node would take a planted
// vecnet.exe before the one on PATH.
func TestWindowsPiExtensionDoesNotStartAPlantedProgram(t *testing.T) {
	node, err := exec.LookPath("node.exe")
	if err != nil {
		t.Fatal("the extension needs Node:", err)
	}
	root, project := windowsHookProject(t)
	installed, marker, log := filepath.Join(root, "installed"), filepath.Join(root, "planted ran"), filepath.Join(root, "argv.json")
	if err := os.Mkdir(installed, 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"vecnet.exe", "vecnet.com"} {
		if err := os.Remove(filepath.Join(project, name)); err != nil {
			t.Fatal(err)
		}
		cliFixtureProgram(t, project, name, "", cliFixtureProgramSpec{Kind: "never-run", Marker: marker})
	}
	cliFixtureProgram(t, installed, "vecnet.exe", "", cliFixtureProgramSpec{Kind: "argv", Log: log})
	extension, harness := filepath.Join(root, "vecnet-p.ts"), filepath.Join(root, "harness.mjs")
	if said, err := windowsHookInstall(root, []string{installed}, "--client", "pi", "--profile", "p", "--bin", "vecnet", "--settings", extension, "--write"); err != nil {
		t.Fatalf("%v\n%s", err, said)
	}
	// The extension gives vecnet 4 s. The first start of the large fixture can take
	// longer on a cold runner, and this test is not about that.
	raw, err := os.ReadFile(extension)
	if err != nil {
		t.Fatal(err)
	}
	patient := bytes.Replace(raw, []byte("const TIMEOUT_MS = 4000;"), []byte("const TIMEOUT_MS = 60000;"), 1)
	if bytes.Equal(patient, raw) {
		t.Fatal("the extension has another time limit")
	}
	if err := os.WriteFile(extension, patient, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(harness, []byte(`
import { pathToFileURL } from "node:url";
const handlers = {};
(await import(pathToFileURL(process.argv[2]).href)).default({ on: (event, handler) => { handlers[event] = handler; }, sendMessage: () => {} });
const session = { getSessionId: () => "s", getSessionFile: () => undefined, getEntries: () => [] };
await handlers.before_agent_start({ messageType: "user" }, { mode: "tui", sessionManager: session, ui: { notify: () => {} } });
`), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, node, "--experimental-strip-types", "--no-warnings", harness, extension)
	cmd.Dir = project
	cmd.Env = append(os.Environ(), "PATH="+installed)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Errorf("a program planted in the project ran: %v", err)
	}
	var argv []string
	if raw, err := os.ReadFile(log); err != nil || json.Unmarshal(raw, &argv) != nil || !slices.Equal(argv, []string{"hook", "--client", "pi", "--profile", "p", "--event", "user-prompt"}) {
		t.Errorf("the installed program got %q %v", raw, err)
	}
}
