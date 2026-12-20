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

// The driver's cgroup data decides both hub placement inputs: whether the
// driver is already inside a build2 scope and which user-manager slice holds
// it. The cgroup fixtures use the test's own uid because userSlice only
// trusts the user manager of the invoking user.
func testUser(uid string) string { return "user@" + uid + ".service" }

func TestUserSlice(t *testing.T) {
	uid := strconv.Itoa(os.Getuid())
	other := "user@" + strconv.Itoa(os.Getuid()+1) + ".service"
	for _, tc := range []struct {
		name string
		data string
		want string
	}{
		{"host slice", "0::/user.slice/user-" + uid + ".slice/" + testUser(uid) + "/agent-build.slice/build2-419-2053.scope\n", "agent-build.slice"},
		{"default slice", "0::/user.slice/user-" + uid + ".slice/" + testUser(uid) + "/app.slice/build2-419-2053.scope\n", "app.slice"},
		{"deepest slice wins", "0::/" + testUser(uid) + "/agent.slice/agent-build.slice/agent-build-lane.slice/build2-1.scope\n", "agent-build-lane.slice"},
		{"driver in slice outside build2", "0::/user.slice/user-" + uid + ".slice/" + testUser(uid) + "/agent-build.slice/session-1.scope\n", "agent-build.slice"},
		{"user manager root", "0::/user.slice/user-" + uid + ".slice/" + testUser(uid) + "/run-u5.scope\n", ""},
		{"session scope outside the user manager", "0::/user.slice/user-" + uid + ".slice/session-3447.scope\n", ""},
		{"another user's manager", "0::/user.slice/user-0.slice/" + other + "/app.slice/build2-1.scope\n", ""},
		{"v1 line only", "1:name=systemd:/user.slice/user-1000.slice\n", ""},
		{"empty", "", ""},
	} {
		if got := userSlice(tc.data); got != tc.want {
			t.Errorf("%s: userSlice(%q) = %q, want %q", tc.name, tc.data, got, tc.want)
		}
	}
}

func TestHubLaunch(t *testing.T) {
	const exe, dir = "/bin/vecnet-bench", "/tmp/vecnet-bench-1"
	uid := strconv.Itoa(os.Getuid())
	user := "user@" + uid + ".service"
	serve := []string{exe, "-serve", "-data-dir", dir}
	limitedProps := []string{"-p", "CPUQuota=100%", "-p", "MemoryMax=512M", "-p", "MemorySwapMax=0"}
	// A systemd-run --user scope without --slice lands in the user manager's
	// default app.slice, so hubLaunch passes the driver's own slice whenever
	// one can be derived from its cgroup.
	scoped := func(slice string, props ...string) []string {
		argv := []string{"systemd-run", "--user", "--scope", "--quiet"}
		if slice != "" {
			argv = append(argv, "--slice="+slice)
		}
		argv = append(append(argv, props...), "--")
		return append(argv, serve...)
	}
	busEnv := []string{
		"XDG_RUNTIME_DIR=/run/user/" + uid,
		"DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/" + uid + "/bus",
	}
	for _, tc := range []struct {
		name     string
		mode     string
		cgroup   string
		wantArgv []string
		wantEnv  []string
		noEnv    []string
	}{
		{
			name:     "limited in build2 scope under the host slice keeps its stricter scope there",
			mode:     "limited",
			cgroup:   "0::/user.slice/user-" + uid + ".slice/" + user + "/agent-build.slice/build2-419-2053.scope\n",
			wantArgv: scoped("agent-build.slice", limitedProps...),
			wantEnv:  append([]string{"VECNET_SQLITE_SYNCHRONOUS=full", "VECNET_BENCH_PARENT_PID=17", "GOMAXPROCS=1"}, busEnv...),
		},
		{
			name:     "limited in build2 scope without the host slice stays in the default slice",
			mode:     "limited",
			cgroup:   "0::/user.slice/user-" + uid + ".slice/" + user + "/app.slice/build2-419-2053.scope\n",
			wantArgv: scoped("app.slice", limitedProps...),
			wantEnv:  append([]string{"VECNET_SQLITE_SYNCHRONOUS=full", "VECNET_BENCH_PARENT_PID=17", "GOMAXPROCS=1"}, busEnv...),
		},
		{
			name:     "unconstrained in build2 scope runs directly",
			mode:     "unconstrained",
			cgroup:   "0::/user.slice/user-" + uid + ".slice/" + user + "/agent-build.slice/build2-419-2053.scope\n",
			wantArgv: serve,
			wantEnv:  []string{"VECNET_SQLITE_SYNCHRONOUS=full", "VECNET_BENCH_PARENT_PID=17"},
			noEnv:    []string{"GOMAXPROCS=", "XDG_RUNTIME_DIR=", "DBUS_SESSION_BUS_ADDRESS="},
		},
		{
			name:     "limited outside build2 scope and outside the user manager keeps the default placement",
			mode:     "limited",
			cgroup:   "0::/user.slice/user-" + uid + ".slice/session-3447.scope\n",
			wantArgv: scoped("", limitedProps...),
			wantEnv:  append([]string{"VECNET_SQLITE_SYNCHRONOUS=full", "VECNET_BENCH_PARENT_PID=17", "GOMAXPROCS=1"}, busEnv...),
		},
		{
			name:     "limited outside build2 scope but inside the host slice joins it",
			mode:     "limited",
			cgroup:   "0::/user.slice/user-" + uid + ".slice/" + user + "/agent-build.slice/session-1.scope\n",
			wantArgv: scoped("agent-build.slice", limitedProps...),
			wantEnv:  append([]string{"VECNET_SQLITE_SYNCHRONOUS=full", "VECNET_BENCH_PARENT_PID=17", "GOMAXPROCS=1"}, busEnv...),
		},
		{
			name:     "unconstrained outside build2 scope gets an unlimited scope in the driver's slice",
			mode:     "unconstrained",
			cgroup:   "0::/user.slice/user-" + uid + ".slice/" + user + "/agent-build.slice/session-1.scope\n",
			wantArgv: scoped("agent-build.slice"),
			wantEnv: append([]string{"VECNET_SQLITE_SYNCHRONOUS=full", "VECNET_BENCH_PARENT_PID=17",
				"GOMAXPROCS=" + strconv.Itoa(runtime.NumCPU())}, busEnv...),
		},
		{
			name:     "unconstrained outside the user manager keeps the default placement",
			mode:     "unconstrained",
			cgroup:   "0::/user.slice/user-" + uid + ".slice/session-3447.scope\n",
			wantArgv: scoped(""),
			wantEnv: append([]string{"VECNET_SQLITE_SYNCHRONOUS=full", "VECNET_BENCH_PARENT_PID=17",
				"GOMAXPROCS=" + strconv.Itoa(runtime.NumCPU())}, busEnv...),
		},
	} {
		argv, env := hubLaunch(tc.mode, tc.cgroup, exe, dir, 17)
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
