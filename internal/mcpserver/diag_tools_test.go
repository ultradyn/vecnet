package mcpserver

import (
	"testing"

	"github.com/XertroV/vecnet/internal/mcpdiag"
)

// TestDiagnosticsNameEveryTool: mcpdiag records a tool name only from its own
// list, so a tool added here and not there would be logged as "unknown".
func TestDiagnosticsNameEveryTool(t *testing.T) {
	var ring mcpdiag.Buffer
	for name := range tools().byName {
		ring.Emit("mcp.request", map[string]any{"method": "tools/call", "tool_name": name})
		records := ring.Snapshot(mcpdiag.Filter{Limit: 1})
		if len(records) != 1 || records[0].Fields["tool_name"] != name {
			t.Errorf("%s is not in the tool names of internal/mcpdiag: %+v", name, records)
		}
	}
}
