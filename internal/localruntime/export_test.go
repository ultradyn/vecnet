package localruntime

import (
	"testing"
	"testing/fstest"
)

// ChangeUnitTemplate makes the running build generate a different unit, as a
// later release may, until the test ends.
func ChangeUnitTemplate(t *testing.T, change func(string) string) {
	t.Helper()
	before := makeUnit
	makeUnit = func(home, node, release string) []byte {
		text := string(before(home, node, release))
		if change(text) == text {
			t.Error("the test did not change the template")
		}
		return []byte(change(text))
	}
	t.Cleanup(func() { makeUnit = before })
}

// StageFewAssets makes releases small until the test ends.
func StageFewAssets(t *testing.T) {
	t.Helper()
	before := connectorAssets
	connectorAssets = []assetTree{{fstest.MapFS{"src/codex/delivery-main.ts": {Data: []byte("entry")}, "package.json": {Data: []byte("{}")}}, "connectors/launcher/"}}
	t.Cleanup(func() { connectorAssets = before })
}
