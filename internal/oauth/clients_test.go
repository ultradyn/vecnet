package oauth_test

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/oauth"
	"github.com/XertroV/vecnet/internal/testhub"
)

type syncLogBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncLogBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncLogBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// POST /oauth/register logs a warning when the client table is full, rate-limited
// to at most once a minute because anyone can call the route.
func TestRegisterClientCapLogsRateLimitedWarning(t *testing.T) {
	env := testhub.Start(t)
	fillClients(t, env, oauth.MaxClients)

	var logs syncLogBuf
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	warnCount := func() int {
		t.Helper()
		n := 0
		for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
			if line == "" {
				continue
			}
			var rec map[string]any
			if err := json.Unmarshal([]byte(line), &rec); err != nil {
				t.Fatalf("log line not JSON: %v (%q)", err, line)
			}
			if rec["level"] == "WARN" && strings.Contains(rec["msg"].(string), "registration cap") {
				if lim, ok := rec["limit"].(float64); !ok || int(lim) != oauth.MaxClients {
					t.Errorf("warning limit = %v, want %d", rec["limit"], oauth.MaxClients)
				}
				n++
			}
		}
		return n
	}

	// First 503 logs a warning; a second right after is suppressed.
	if code := registerStatus(t, env); code != http.StatusServiceUnavailable {
		t.Fatalf("first register at cap: %d", code)
	}
	if code := registerStatus(t, env); code != http.StatusServiceUnavailable {
		t.Fatalf("second register at cap: %d", code)
	}
	if got := warnCount(); got != 1 {
		t.Fatalf("warn count after two immediate 503s = %d, want 1\nlogs:\n%s", got, logs.String())
	}

	// Still suppressed inside one minute.
	env.Now.Advance(59 * time.Second)
	if code := registerStatus(t, env); code != http.StatusServiceUnavailable {
		t.Fatalf("register at 59s: %d", code)
	}
	if got := warnCount(); got != 1 {
		t.Fatalf("warn count at 59s = %d, want 1\nlogs:\n%s", got, logs.String())
	}

	// Once a minute has passed, logs again.
	env.Now.Advance(2 * time.Second)
	if code := registerStatus(t, env); code != http.StatusServiceUnavailable {
		t.Fatalf("register at 61s: %d", code)
	}
	if got := warnCount(); got != 2 {
		t.Fatalf("warn count at 61s = %d, want 2\nlogs:\n%s", got, logs.String())
	}
}
