package cli

import (
	"bytes"
	"os"
	"strings"
	"testing"
)

// unboundAppHookFixture has no binding and no delivery state yet.
func unboundAppHookFixture(t *testing.T) *appHookFixture {
	t.Helper()
	f := newAppHookFixture(t)
	for _, path := range []string{f.path, f.env["VECNET_CODEX_BINDINGS"]} {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

// codexBind runs `codex bind` and gives the new row the generation that run passes.
func (f *appHookFixture) codexBind(t *testing.T) (int, string, string) {
	t.Helper()
	var out, errs bytes.Buffer
	code := RunContext(t.Context(), []string{"--net", "p", "codex", "bind", "--thread", bindT1, "--codex-home", f.env["CODEX_HOME"]}, strings.NewReader(""), &out, &errs, func(k string) string { return f.env[k] })
	if code == 0 {
		f.updateOwner(t, func(b *codexBinding) { b.Generation = appHookGeneration })
	}
	return code, out.String(), errs.String()
}

func (f *appHookFixture) setFailure(failure string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failure = failure
}

// The connector reports a new binding as ready before its first claim. A wake that
// comes in between is newer than the binding and must be sent.
func TestCodexBindTakesTheCursor(t *testing.T) {
	f := unboundAppHookFixture(t)
	f.add(t, "wake", "waiting before the binding", "")
	if code, _, errs := f.codexBind(t); code != 0 {
		t.Fatalf("bind: exit %d, %s", code, errs)
	}
	f.add(t, "wake", "before the first claim", "")
	got, _, _ := f.run(t, "c1", "wake")
	appHookIDs(t, got, "dly_2")
}

func TestCodexBindCursorOutlastsAnOutage(t *testing.T) {
	f := unboundAppHookFixture(t)
	if code, _, errs := f.codexBind(t); code != 0 {
		t.Fatalf("bind: exit %d, %s", code, errs)
	}
	f.setFailure("500")
	if got, out, _ := f.run(t, "c1", "wake"); !got.Retry {
		t.Fatalf("outage: %s", out)
	}
	f.add(t, "wake", "during the outage", "")
	f.setFailure("")
	got, _, _ := f.run(t, "c2", "wake")
	appHookIDs(t, got, "dly_1")
}

// Without the cursor the binding could not keep its promise.
func TestCodexBindNeedsTheEventLog(t *testing.T) {
	for _, failure := range []string{"500", "no cursor"} {
		t.Run(failure, func(t *testing.T) {
			f := unboundAppHookFixture(t)
			f.setFailure(failure)
			if code, _, errs := f.codexBind(t); code == 0 || errs == "" {
				t.Fatalf("exit %d, stderr %q", code, errs)
			}
			if _, err := os.Stat(f.env["VECNET_CODEX_BINDINGS"]); !os.IsNotExist(err) {
				t.Fatal("a binding was written", err)
			}
			f.setFailure("")
			if code, _, errs := f.codexBind(t); code != 0 {
				t.Fatalf("bind again: exit %d, %s", code, errs)
			}
		})
	}
}

// Wakes that waited for an ended binding still go to the next one.
func TestCodexBindKeepsAnExistingCursor(t *testing.T) {
	f := newAppHookFixture(t)
	f.add(t, "wake", "after the cursor", "")
	if err := os.Remove(f.env["VECNET_CODEX_BINDINGS"]); err != nil {
		t.Fatal(err)
	}
	if code, _, errs := f.codexBind(t); code != 0 {
		t.Fatalf("bind: exit %d, %s", code, errs)
	}
	got, _, _ := f.run(t, "c1", "wake")
	appHookIDs(t, got, "dly_1")
}

// A binding from an older version has no cursor before its first claim.
func TestCodexBindingWithoutACursorStillWorks(t *testing.T) {
	f := newAppHookFixture(t)
	if err := os.Remove(f.path); err != nil {
		t.Fatal(err)
	}
	f.add(t, "wake", "old", "")
	got, _, _ := f.run(t, "c1", "wake")
	appHookIDs(t, got)
	f.add(t, "wake", "new", "")
	got, _, _ = f.run(t, "c2", "wake")
	appHookIDs(t, got, "dly_2")
}
