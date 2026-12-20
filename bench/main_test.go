//go:build linux

package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"runtime"
	"strconv"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/testhub"
)

// Exercise the harness against real HTTP handlers, migrations and SQLite,
// including spill, event consumption, ack, receipts and presence fan-out.
func TestHarnessSmoke(t *testing.T) {
	env := testhub.Start(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/bench/storage":
			s, e := readStorage(env.Hub.DB, env.Hub.Cfg.DataDir)
			if e != nil {
				t.Error(e)
				w.WriteHeader(500)
				return
			}
			_ = json.NewEncoder(w).Encode(s)
		case "/bench/snapshot":
			_ = json.NewEncoder(w).Encode(readSnapshot())
		default:
			proxyReq := r.Clone(r.Context())
			proxyReq.RequestURI = ""
			proxyReq.URL.Scheme = "http"
			proxyReq.URL.Host = env.URL[len("http://"):]
			resp, e := http.DefaultClient.Do(proxyReq)
			if e != nil {
				t.Error(e)
				w.WriteHeader(502)
				return
			}
			defer resp.Body.Close()
			w.WriteHeader(resp.StatusCode)
			var body json.RawMessage
			if resp.StatusCode != 204 {
				if e = json.NewDecoder(resp.Body).Decode(&body); e == nil {
					_, _ = w.Write(body)
				}
			}
		}
	}))
	defer srv.Close()
	c := &client{srv.URL, env.OperatorSecret, &http.Client{Timeout: 10 * time.Second}}
	v, e := measureSends(c, 16384, 2, 2, time.Nanosecond, 6)
	if e != nil {
		t.Fatal(e)
	}
	got := v.(map[string]any)
	n := got["accepted"].(int)
	if n < 6 || got["spilled"].(int) != n {
		t.Fatalf("accepted/spilled = %v/%v", got["accepted"], got["spilled"])
	}
	delta := got["storage"].(storage)
	if delta.BlobBytes != int64(n*16384) || delta.Rows["deliveries"] != int64(n*2) {
		t.Fatalf("blob bytes %d, deliveries %d", delta.BlobBytes, delta.Rows["deliveries"])
	}
	if got["presence"].(map[string]any)["events"].(int64) < 200 {
		t.Fatal("presence fanout missing")
	}
	var processed int
	if e = env.Hub.DB.QueryRow("SELECT count(*) FROM deliveries WHERE state='processed'").Scan(&processed); e != nil || processed != n*2 {
		t.Fatalf("processed %d, err %v", processed, e)
	}
}

func TestInBuild2Scope(t *testing.T) {
	for _, tc := range []struct {
		name string
		data string
		want bool
	}{
		{"scope", "0::/user.slice/user-1000.slice/user@1000.service/app.slice/build2-419-2053.scope\n", true},
		{"nested under scope", "0::/user@1000.service/agent-build.slice/build2-419-2053.scope/child\n", true},
		{"other scope", "0::/user.slice/user-1000.slice/user@1000.service/app.slice/run-u5.scope\n", false},
		{"no scope", "0::/user.slice/user-1000.slice/user@1000.service/app.slice\n", false},
		{"v1 line only", "1:name=systemd:/user.slice/user-1000.slice\n", false},
		{"empty", "", false},
	} {
		if got := inBuild2Scope(tc.data); got != tc.want {
			t.Errorf("%s: inBuild2Scope(%q) = %v, want %v", tc.name, tc.data, got, tc.want)
		}
	}
}

func TestHubLaunch(t *testing.T) {
	const exe, dir = "/bin/vecnet-bench", "/tmp/vecnet-bench-1"
	uid := strconv.Itoa(os.Getuid())
	serve := []string{exe, "-serve", "-data-dir", dir}
	scopedLimited := append([]string{"systemd-run", "--user", "--scope", "--quiet",
		"-p", "CPUQuota=100%", "-p", "MemoryMax=512M", "-p", "MemorySwapMax=0", "--"}, serve...)
	scopedUnconstrained := append([]string{"systemd-run", "--user", "--scope", "--quiet", "--"}, serve...)
	busEnv := []string{
		"XDG_RUNTIME_DIR=/run/user/" + uid,
		"DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/" + uid + "/bus",
	}
	for _, tc := range []struct {
		name     string
		mode     string
		nested   bool
		wantArgv []string
		wantEnv  []string
		noEnv    []string
	}{
		{
			name:     "limited in build2 scope keeps its stricter scope",
			mode:     "limited",
			nested:   true,
			wantArgv: scopedLimited,
			wantEnv:  append([]string{"VECNET_SQLITE_SYNCHRONOUS=full", "VECNET_BENCH_PARENT_PID=17", "GOMAXPROCS=1"}, busEnv...),
		},
		{
			name:     "unconstrained in build2 scope runs directly",
			mode:     "unconstrained",
			nested:   true,
			wantArgv: serve,
			wantEnv:  []string{"VECNET_SQLITE_SYNCHRONOUS=full", "VECNET_BENCH_PARENT_PID=17"},
			noEnv:    []string{"GOMAXPROCS=", "XDG_RUNTIME_DIR=", "DBUS_SESSION_BUS_ADDRESS="},
		},
		{
			name:     "limited outside build2 scope gets its own scope",
			mode:     "limited",
			nested:   false,
			wantArgv: scopedLimited,
			wantEnv:  append([]string{"VECNET_SQLITE_SYNCHRONOUS=full", "VECNET_BENCH_PARENT_PID=17", "GOMAXPROCS=1"}, busEnv...),
		},
		{
			name:     "unconstrained outside build2 scope gets an unlimited scope",
			mode:     "unconstrained",
			nested:   false,
			wantArgv: scopedUnconstrained,
			wantEnv: append([]string{"VECNET_SQLITE_SYNCHRONOUS=full", "VECNET_BENCH_PARENT_PID=17",
				"GOMAXPROCS=" + strconv.Itoa(runtime.NumCPU())}, busEnv...),
		},
	} {
		argv, env := hubLaunch(tc.mode, tc.nested, exe, dir, 17)
		if !reflect.DeepEqual(argv, tc.wantArgv) {
			t.Errorf("%s: argv = %q, want %q", tc.name, argv, tc.wantArgv)
		}
		for _, want := range tc.wantEnv {
			found := false
			for _, have := range env {
				if have == want {
					found = true
					break
				}
			}
			if !found {
				t.Errorf("%s: env %q missing from %q", tc.name, want, env)
			}
		}
		for _, prefix := range tc.noEnv {
			for _, have := range env {
				if len(have) >= len(prefix) && have[:len(prefix)] == prefix {
					t.Errorf("%s: env %q unexpectedly starts with %q", tc.name, have, prefix)
				}
			}
		}
	}
}
