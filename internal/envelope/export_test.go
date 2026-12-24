package envelope

import (
	"sync"
	"testing"
)

// BreakSchema makes the embedded schema one that does not compile, until the
// test ends.
func BreakSchema(t *testing.T) {
	old := compiled
	compiled = sync.OnceValues(func() (schemaSet, error) { return compileSchemas([]byte(`{"$defs":{}}`)) })
	t.Cleanup(func() { compiled = old })
}
