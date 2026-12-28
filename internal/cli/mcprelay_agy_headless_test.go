package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/XertroV/vecnet/internal/clientproc"
)

func TestAgyHeadlessArgs(t *testing.T) {
	for _, tc := range []struct {
		argv []string
		want bool
	}{
		{[]string{"agy"}, false},
		{[]string{"agy", "-p", "x"}, true},
		{[]string{"agy", "-print", "x"}, true},
		{[]string{"agy", "--print=x"}, true},
		{[]string{"agy", "--prompt", "x"}, true},
		{[]string{"agy", "-prompt=x"}, true},
		{[]string{"agy", "--p", "x"}, true},
		{[]string{"agy", "--p=x"}, true},
		{[]string{"agy", "--input-format", "stream-json", "--output-format", "stream-json"}, true},
		{[]string{"agy", "--input-format=stream-json"}, true},
		{[]string{"agy", "-input-format", "stream-json", "-output-format", "stream-json"}, true},
		{[]string{"agy", "-input-format=stream-json", "-output-format=stream-json"}, true},
		{[]string{"agy", "-input-format", "text"}, false},
		{[]string{"agy", "--input-format", "text"}, false},
		{[]string{"agy", "-output-format", "stream-json"}, false},
		{[]string{"agy", "--output-format", "json"}, false},
		{[]string{"agy", "--output-format", "stream-json"}, false},
		{[]string{"agy", "acp"}, true},
		{[]string{"agy", "--dangerously-skip-permissions", "acp"}, true},
		{[]string{"agy", "-c", "acp"}, true},
		{[]string{"agy", "--model", "m", "acp"}, true},
		{[]string{"agy", "--model=m", "acp"}, true},
		{[]string{"agy", "-i", "x", "acp"}, true},
		{[]string{"agy", "--", "acp"}, true},
		{[]string{"agy", "-i", "acp"}, false},
		{[]string{"agy", "--prompt-interactive", "acp"}, false},
		{[]string{"agy", "--model", "acp"}, false},
		{[]string{"agy", "-model", "acp"}, false},
		{[]string{"agy", "-r", "acp"}, false},
		{[]string{"agy", "-i", "x"}, false},
		{[]string{"agy", "--prompt-interactive", "x"}, false},
		{[]string{"agy", "-i", "x", "--print-timeout", "5m"}, false},
		{[]string{"agy", "--", "-p"}, false},
		{[]string{"agy", "-i", "-p"}, false},
		{[]string{"agy", "--prompt-interactive", "--print"}, false},
		{[]string{"agy", "--model", "-p"}, false},
		{[]string{"agy", "--resume", "--print"}, false},
		{[]string{"agy", "--add-dir", "-p"}, false},
		{[]string{"agy", "--settings", "--input-format=stream-json"}, false},
		{[]string{"agy", "--input-format", "-p"}, false},
		{[]string{"agy", "server", "run"}, false},
		{nil, false},
		{[]string{"-p"}, false},
	} {
		if got := clientproc.AgyHeadlessArgs(tc.argv); got != tc.want {
			t.Errorf("AgyHeadlessArgs(%q) = %v, want %v", tc.argv, got, tc.want)
		}
	}
}

// When the relay knows its agy host is headless, tools/list omits vecnet_wait,
// calling vecnet_wait is refused immediately without hub traffic, and
// toolSummary is still stripped on other tool calls.
func TestMCPRelayAgyHeadlessOmitsAndRefusesWait(t *testing.T) {
	old := agyHeadlessHost
	agyHeadlessHost = func() bool { return true }
	t.Cleanup(func() { agyHeadlessHost = old })

	const listBody = `{"jsonrpc":"2.0","id":1,"result":{"tools":[{"name":"vecnet_inbox","inputSchema":{"properties":{}}}]}}`
	var eventCalls atomic.Int32
	var waitForwarded atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/hub/identity":
			http.NotFound(w, r)
		case "/v1/events":
			eventCalls.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		case "/mcp":
			body, _ := io.ReadAll(r.Body)
			if strings.Contains(string(body), "vecnet_wait") {
				waitForwarded.Store(true)
			}
			var req map[string]json.RawMessage
			_ = json.Unmarshal(body, &req)
			w.Header().Set("Content-Type", "application/json")
			if string(req["method"]) == `"tools/list"` {
				_, _ = w.Write([]byte(listBody))
				return
			}
			var p struct {
				Name      string          `json:"name"`
				Arguments json.RawMessage `json:"arguments"`
			}
			_ = json.Unmarshal(req["params"], &p)
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"name":%q,"arguments":%s}}`, req["id"], p.Name, string(p.Arguments))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	dir := t.TempDir()
	cfg := filepath.Join(dir, "config.toml")
	if err := cliFixtureWriteFile(cfg, []byte(fmt.Sprintf("[profiles.p]\nhub = %q\nsecret = \"vn_peer_test\"\nallow_insecure_http = true\n", srv.URL)), 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{
		"HOME":              dir,
		"XDG_CONFIG_HOME":   dir,
		"XDG_CACHE_HOME":    filepath.Join(dir, "cache"),
		"VECNET_CONFIG":     cfg,
		"VECNET_MCP_CLIENT": "agy",
	}
	stdin := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"vecnet_inbox","arguments":{"toolSummary":"strip me","limit":5}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"vecnet_wait","arguments":{"timeout_seconds":30,"toolSummary":"wait"}}}`,
		"",
	}, "\n")
	var out, errs bytes.Buffer
	code := RunContext(context.Background(), []string{"--net", "p", "mcp"}, strings.NewReader(stdin), &out, &errs, func(k string) string { return env[k] })
	if code != 0 || errs.String() != "" {
		t.Fatalf("relay exit=%d stderr=%q", code, errs.String())
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("got %d replies, want 3:\n%s", len(lines), out.String())
	}
	// 1. tools/list must not advertise vecnet_wait.
	if lines[0] != listBody {
		t.Fatalf("headless tools/list changed:\n got %s\nwant %s", lines[0], listBody)
	}
	// 2. toolSummary must still be stripped on ordinary calls.
	if strings.Contains(lines[1], "toolSummary") || !strings.Contains(lines[1], `"limit":5`) {
		t.Fatalf("headless inbox call did not strip toolSummary cleanly: %s", lines[1])
	}
	// 3. Direct vecnet_wait call is refused immediately with -32602 and next step.
	var waitResp struct {
		Error *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(lines[2]), &waitResp); err != nil {
		t.Fatal(err)
	}
	if waitResp.Error == nil || waitResp.Error.Code != -32602 ||
		!strings.Contains(waitResp.Error.Message, "headless") ||
		!strings.Contains(waitResp.Error.Message, "vecnet_inbox") {
		t.Fatalf("headless vecnet_wait reply = %s, want -32602 naming headless and vecnet_inbox", lines[2])
	}
	if eventCalls.Load() != 0 || waitForwarded.Load() {
		t.Fatalf("headless vecnet_wait caused hub traffic: events=%d forwarded=%v", eventCalls.Load(), waitForwarded.Load())
	}
}
