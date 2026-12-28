package cli

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestProjectsListTextShowsAppliedAndObservedVersions(t *testing.T) {
	a, root, _ := localRegistryFixture(t)
	now := localRegistryNow()

	// Seed a second project so we cover multiple states in one listing.
	other := filepath.Join(filepath.Dir(root), "other")
	if err := cliFixtureMkdir(other, 0700); err != nil {
		t.Fatal(err)
	}
	third := filepath.Join(filepath.Dir(root), "third")
	if err := cliFixtureMkdir(third, 0700); err != nil {
		t.Fatal(err)
	}

	if _, err := a.observeLocalProject("0.2.8", now); err != nil {
		t.Fatal(err)
	}
	// Repaired from elsewhere to 0.3.0 while observed remains 0.2.8.
	if err := a.updateLocalProject(root, func(p *localProject) error {
		p.AppliedVersion = "0.3.0"
		p.Status = "ready"
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Observed at 0.3.0, never applied yet.
	a.localProjectRoot = other
	if _, err := a.observeLocalProject("0.3.0", now); err != nil {
		t.Fatal(err)
	}

	// Applied at 0.2.8, observed at 0.3.0, pending upgrade.
	a.localProjectRoot = third
	if _, err := a.observeLocalProject("0.3.0", now); err != nil {
		t.Fatal(err)
	}
	if err := a.updateLocalProject(third, func(p *localProject) error {
		p.AppliedVersion = "0.2.8"
		p.Status = "pending"
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	var textOut bytes.Buffer
	a.stdout = &textOut
	if err := a.cmdProjects([]string{"list"}); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(textOut.String(), "\n"), "\n")
	if len(lines) != 3 {
		t.Fatalf("projects list printed %d lines, want 3:\n%s", len(lines), textOut.String())
	}

	byRoot := map[string]string{}
	for _, line := range lines {
		fields := strings.Split(line, "\t")
		if len(fields) < 1 {
			t.Fatalf("empty line in output: %q", textOut.String())
		}
		byRoot[fields[0]] = line
	}

	wantLines := map[string][]string{
		strconv.Quote(root):  {"applied=0.3.0", "observed=0.2.8", "status=ready"},
		strconv.Quote(other): {"applied=-", "observed=0.3.0", "status=-"},
		strconv.Quote(third): {"applied=0.2.8", "observed=0.3.0", "status=pending"},
	}
	for quotedRoot, wants := range wantLines {
		line, ok := byRoot[quotedRoot]
		if !ok {
			t.Fatalf("missing row for %s in:\n%s", quotedRoot, textOut.String())
		}
		for _, want := range wants {
			if !strings.Contains(line, want) {
				t.Errorf("row %q missing %q", line, want)
			}
		}
		if strings.Index(line, "applied=") > strings.Index(line, "observed=") {
			t.Errorf("row %q should show applied= before observed=", line)
		}
	}

	// --json keeps the structured fields unchanged.
	var jsonOut bytes.Buffer
	a.stdout = &jsonOut
	if err := a.cmdProjects([]string{"list", "--json"}); err != nil {
		t.Fatal(err)
	}
	var rows []localProject
	if err := json.Unmarshal(jsonOut.Bytes(), &rows); err != nil {
		t.Fatalf("json output %q: %v", jsonOut.String(), err)
	}
	if len(rows) != 3 {
		t.Fatalf("json rows = %d, want 3", len(rows))
	}
	foundRoot := false
	for _, row := range rows {
		if row.Root == root {
			foundRoot = true
			if row.AppliedVersion != "0.3.0" || row.ObservedVersion != "0.2.8" || row.Status != "ready" {
				t.Fatalf("json row = %+v", row)
			}
		}
	}
	if !foundRoot {
		t.Fatalf("json output missing %s", root)
	}
}
