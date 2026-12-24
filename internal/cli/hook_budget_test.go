package cli

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/envelope"
)

// The fixtures raise hookBudget, so only this test notices a changed product
// value.
func TestHookBudgetProductValue(t *testing.T) {
	if hookBudgetProduct != 1500*time.Millisecond {
		t.Fatalf("hookBudget is %s, want 1.5s", hookBudgetProduct)
	}
}

// A hook test about anything but the deadline must pass on a runner that
// needs longer than the product budget, in-process and in a child process.
func TestHookFixtureOutlastsProductBudget(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(t *testing.T, env map[string]string) string
	}{
		{"in-process", func(t *testing.T, env map[string]string) string {
			out, _ := runHook(t, env, "--event", "user-prompt")
			return out
		}},
		{"child", func(t *testing.T, env map[string]string) string {
			out, err := hookProcess(t, env).Output()
			if err != nil {
				t.Fatal(err)
			}
			return string(out)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, path := hookFixture(t, func(w http.ResponseWriter, r *http.Request) {
				time.Sleep(hookBudgetProduct + 100*time.Millisecond)
				hookPage(w, []envelope.Event{hookEvent(1, "slow runner")}, "e1.1")
			})
			seedHook(t, path, "e1.0")
			if out := tc.run(t, env); !strings.Contains(out, "delivery=dly_1 ") {
				t.Fatalf("the product budget ended the hook: out=%q", out)
			}
			if s := readHookState(t, path); s.PollCursor != "e1.1" {
				t.Fatalf("state=%+v", s)
			}
		})
		if hookBudget != hookBudgetProduct {
			t.Fatalf("budget %s left behind, want %s", hookBudget, hookBudgetProduct)
		}
	}
}

// A test that chose a budget before its fixture keeps it.
func TestHookFixtureKeepsChosenBudget(t *testing.T) {
	setHookBudget(t, time.Nanosecond)
	hookTestEnv(t)
	if hookBudget != time.Nanosecond {
		t.Fatalf("the fixture replaced the test's budget with %s", hookBudget)
	}
}
