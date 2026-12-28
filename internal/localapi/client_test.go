//go:build linux

package localapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// testPaths is a home with a credential and no hub. It is directly under /tmp
// because t.TempDir() can be too deep for a socket path.
func testPaths(t *testing.T) Paths {
	t.Helper()
	home, err := os.MkdirTemp("/tmp", "vn-localapi-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(home); err != nil {
			t.Errorf("remove test home: %v", err)
		}
	})
	p, err := PathsFor(home)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(p.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p.Credential, []byte("vn_principal_test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func dial(t *testing.T, p Paths) *Client {
	t.Helper()
	c, err := Dial(p)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// serve starts a stub hub for one subtest and returns its client.
func serve(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	p := testPaths(t)
	ln, err := net.Listen("unix", p.Socket)
	if err != nil {
		t.Fatal(err)
	}
	hub := &httptest.Server{Listener: ln, Config: &http.Server{Handler: h}}
	hub.Start()
	t.Cleanup(hub.Close)
	return dial(t, p)
}

func TestClient(t *testing.T) {
	// Set before the first request: net/http reads the proxy variables once.
	var proxied atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { proxied.Add(1) }))
	defer proxy.Close()
	t.Setenv("HTTP_PROXY", proxy.URL)
	ctx := context.Background()

	t.Run("request and answer", func(t *testing.T) {
		var got *http.Request
		var body string
		c := serve(t, func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			got, body = r, string(raw)
			io.WriteString(w, `{"api":1,"message_id":"msg_1","next":"waking","from_a_newer_hub":{"x":1}}`)
		})
		var out SendResponse
		if err := c.Do(ctx, "POST", "/v1/local/send?x=1", CallerAgyMCP("r", "c"), SendRequest{To: "agy:b", Text: "hi", Key: "k"}, &out); err != nil {
			t.Fatal(err)
		}
		if out.MessageID != "msg_1" || out.Next != "waking" {
			t.Errorf("answer %+v", out)
		}
		if got.Method != "POST" || got.RequestURI != "/v1/local/send?x=1" || got.Host != "vecnet-local" {
			t.Errorf("%s %s to %s", got.Method, got.RequestURI, got.Host)
		}
		if body != `{"to":"agy:b","text":"hi","hold":false,"key":"k"}` {
			t.Error(body)
		}
		for name, want := range map[string]string{
			"Authorization": "Bearer vn_principal_test", "Vecnet-Local-API": "1", "Vecnet-Local-Caller": "mcp agy r c",
		} {
			if v := got.Header.Get(name); v != want {
				t.Errorf("%s: %q", name, v)
			}
		}
		if !got.Close {
			t.Error("the client keeps its connection, and long-lived processes make a client for every request")
		}
	})

	t.Run("no caller, no body", func(t *testing.T) {
		c := serve(t, func(w http.ResponseWriter, r *http.Request) {
			if v, ok := r.Header["Vecnet-Local-Caller"]; ok || r.ContentLength != 0 {
				t.Errorf("caller %q, %d bytes", v, r.ContentLength)
			}
			w.WriteHeader(http.StatusNoContent)
		})
		if err := c.Do(ctx, "GET", "/v1/local/status", CallerNone, nil, nil); err != nil {
			t.Error(err)
		}
	})

	t.Run("refusal", func(t *testing.T) {
		c := serve(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusConflict)
			io.WriteString(w, `{"error":{"code":"ambiguous_address","message":"more than one session matches","details":{"candidates":[{"address":"agy:b"}]}}}`)
		})
		err := c.Do(ctx, "POST", "/v1/local/send", CallerShell, SendRequest{}, &SendResponse{})
		want := &Error{Status: 409, Code: "ambiguous_address", Message: "more than one session matches",
			Details: map[string]any{"candidates": []any{map[string]any{"address": "agy:b"}}}}
		var got *Error
		if !errors.As(err, &got) || !reflect.DeepEqual(got, want) {
			t.Errorf("%#v", err)
		}
	})

	t.Run("a redirect is not followed", func(t *testing.T) {
		c := serve(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/elsewhere" {
				t.Error("followed")
				return
			}
			http.Redirect(w, r, "/elsewhere", http.StatusFound)
		})
		err := c.Do(ctx, "GET", "/v1/local/whoami", CallerShell, nil, &Whoami{})
		var got *Error
		if !errors.As(err, &got) || got.Status != 302 {
			t.Error(err)
		}
	})

	for name, answer := range map[string]http.HandlerFunc{
		"bare 502": func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) },
		"502 page": func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadGateway)
			io.WriteString(w, "<h1>Bad Gateway</h1>")
		},
		"empty body":        func(http.ResponseWriter, *http.Request) {},
		"broken connection": func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) },
	} {
		t.Run(name, func(t *testing.T) {
			if err := serve(t, answer).Do(ctx, "GET", "/v1/local/whoami", CallerShell, nil, &Whoami{}); !errors.Is(err, ErrDown) {
				t.Error(err)
			}
		})
	}

	t.Run("half an answer", func(t *testing.T) {
		c := serve(t, func(w http.ResponseWriter, _ *http.Request) {
			io.WriteString(w, `{"api":1,"message_id":`)
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler)
		})
		err := c.Do(ctx, "POST", "/v1/local/send", CallerShell, SendRequest{}, &SendResponse{})
		if !errors.Is(err, ErrDown) || !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Error(err)
		}
	})

	t.Run("a caller that cannot be sent", func(t *testing.T) {
		c := serve(t, func(http.ResponseWriter, *http.Request) { t.Error("the hub got a request") })
		for _, id := range []string{"c\nd", "c\x7f"} {
			if err := c.Do(ctx, "GET", "/v1/local/whoami", CallerAgyMCP("r", id), nil, &Whoami{}); err == nil || err.Error() != TextCallerUnknown {
				t.Errorf("%q: %v", id, err)
			}
		}
	})

	t.Run("a refusal without a code", func(t *testing.T) {
		c := serve(t, func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "hello") })
		err := c.Do(ctx, "GET", "/v1/local/whoami", CallerShell, nil, &Whoami{})
		if err == nil || !strings.HasPrefix(err.Error(), "local hub 200: cannot read the answer: ") {
			t.Error(err)
		}
		if got := (&Error{Status: 409, Code: "self_address", Message: "that is this session"}).Error(); got != "local hub 409 self_address: that is this session" {
			t.Error(got)
		}
	})

	t.Run("cancelled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(ctx)
		c := serve(t, func(_ http.ResponseWriter, r *http.Request) {
			io.Copy(io.Discard, r.Body) // the server notices a closed connection only after this
			cancel()
			<-r.Context().Done()
		})
		if err := c.Do(ctx, "POST", "/v1/local/wait", CallerShell, struct{}{}, &WaitResponse{}); !errors.Is(err, context.Canceled) || errors.Is(err, ErrDown) {
			t.Error(err)
		}
	})

	if n := proxied.Load(); n != 0 {
		t.Errorf("the proxy saw %d requests", n)
	}
}

func TestStore(t *testing.T) {
	const (
		lost    = ""
		stored  = `{"api":1,"message_id":"msg_1","stored":true}`
		refused = `{"error":{"code":"unknown_address","message":"no","details":{}}}`
	)
	for name, c := range map[string]struct {
		answers []string // one for each request
		want    error    // nil when it is stored
	}{
		"stored":                    {[]string{stored}, nil},
		"refused":                   {[]string{refused}, &Error{}},
		"lost, then stored":         {[]string{lost, stored}, nil},
		"unclear, then stored":      {[]string{`{}`, stored}, nil},
		"not JSON, then stored":     {[]string{"<html>", stored}, nil},
		"lost twice":                {[]string{lost, lost}, ErrUnsure},
		"lost, then refused":        {[]string{lost, refused}, ErrUnsure},
		"lost, then unclear":        {[]string{lost, `{}`}, ErrUnsure},
		"the first answer was late": {[]string{"late", stored}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			p := testPaths(t)
			ln, err := net.Listen("unix", p.Socket)
			if err != nil {
				t.Fatal(err)
			}
			var bodies []string // the requests come one after the other
			hub := &httptest.Server{Listener: ln, Config: &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				bodies = append(bodies, string(raw))
				if len(bodies) > len(c.answers) {
					return
				}
				switch answer := c.answers[len(bodies)-1]; answer {
				case lost:
					panic(http.ErrAbortHandler)
				case "late":
					<-r.Context().Done()
				case refused:
					w.WriteHeader(http.StatusNotFound)
					fallthrough
				default:
					io.WriteString(w, answer)
				}
			})}}
			hub.Start()
			sent, err := Store(context.Background(), p, 2*time.Second, "/v1/local/send", CallerShell, SendRequest{Key: "k"})
			hub.Close()
			var no *Error
			if _, refusal := c.want.(*Error); refusal && !errors.As(err, &no) || !refusal && !errors.Is(err, c.want) || (sent.MessageID == "msg_1") != (c.want == nil) {
				t.Errorf("%+v, %v", sent, err)
			}
			if len(bodies) != len(c.answers) || bodies[0] != bodies[len(bodies)-1] {
				t.Errorf("requests: %q", bodies)
			}
		})
	}
	// Nothing listens, so nothing can be stored.
	if _, err := Store(context.Background(), testPaths(t), 2*time.Second, "/v1/local/send", CallerShell, SendRequest{}); !errors.Is(err, ErrDown) || errors.Is(err, ErrUnsure) {
		t.Errorf("no socket: %v", err)
	}
}

func TestClientWithoutAHub(t *testing.T) {
	p := testPaths(t)
	do := func() error {
		return dial(t, p).Do(context.Background(), "GET", "/v1/local/status", CallerNone, nil, &Status{})
	}
	if err := do(); !errors.Is(err, ErrDown) {
		t.Errorf("no socket: %v", err)
	}
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: p.Socket, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	ln.SetUnlinkOnClose(false)
	ln.Close()
	if _, err := os.Stat(p.Socket); err != nil {
		t.Fatal(err)
	}
	if err := do(); !errors.Is(err, ErrDown) || !errors.Is(err, syscall.ECONNREFUSED) {
		t.Errorf("stale socket: %v", err)
	}
	if err := os.Remove(p.Credential); err != nil {
		t.Fatal(err)
	}
	if _, err := Dial(p); !errors.Is(err, ErrDown) {
		t.Errorf("no credential: %v", err)
	}
	if err := os.WriteFile(p.Credential, []byte("vn_principal_test\nx\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Dial(p); err == nil || errors.Is(err, ErrDown) || !strings.HasPrefix(err.Error(), p.Credential+" is damaged. ") {
		t.Errorf("a credential of two lines: %v", err)
	}
}

// Each body is the example of the contract's section 5. It must decode with
// no key left over and encode to the same keys and values.
func TestBodies(t *testing.T) {
	const message = `{"message_id":"msg_1","thread_id":"thr_1","delivery_id":"dly_1","in_reply_to":null,"from":"agy:b","from_name":"quiet-lantern-m2d7","to":"claude:a","hold":true,"sent_at":"2026-12-24T10:00:00.000Z","text":"Hi","truncated":true,"status":"waiting"}`
	for _, c := range []struct {
		v    any
		body string
	}{
		{&HookRequest{}, `{"client":"claude","event":"prompt","session_id":"a","source":"clear","client_dir":"/home/u/.claude","cwd":"/work/app","title":"t","model":"m","tmux_pane":"%3","continuation":true,"termination":"NO_TOOL_CALL","launch_token":"l","background":true,"teammate":true,"retry":true}`},
		{&HookResponse{}, `{"api":1,"registered":true,"peer":"peer_1","address":"claude:a","name":"astral-golem-k3x9","lease":"b1","messages":[` + message + `],"more":2,"notices":[{"id":12,"text":"vecnet local: x"}],"ask_wait":true}`},
		{&ShownRequest{}, `{"peer":"peer_1","lease":"b1","items":[{"delivery_id":"dly_1","full":true}],"notices":[12]}`},
		{&ExcludeRequest{}, `{"client":"claude","session_id":"a"}`},
		{&WaitResponse{}, `{"api":1,"result":"restart","retry_ms":1000}`},
		{&Whoami{}, `{"api":1,"address":"agy:b","name":"quiet-lantern-m2d7","client":"agy","parent":"claude:a","wake":true}`},
		{&SendRequest{}, `{"to":"agy:b","text":"Hi","hold":true,"key":"5f"}`},
		{&ReplyRequest{}, `{"message_id":"msg_1","text":"Done.","hold":true,"key":"91"}`},
		{&SendResponse{}, `{"api":1,"message_id":"msg_1","thread_id":"thr_1","to":"agy:b","to_name":"quiet-lantern-m2d7","stored":true,"next":"waking"}`},
		{&Candidate{}, `{"address":"agy:b","name":"quiet-lantern-m2d7","state":"idle","cwd":"/work/app","pid":4242}`},
		{&Inbox{}, `{"api":1,"peer":"peer_1","lease":"b1","messages":[` + message + `],"more":1}`},
		{&Thread{}, `{"api":1,"thread_id":"thr_1","messages":[` + message + `],"next_after":"msg_1"}`},
		{&SessionList{}, `{"api":1,"you":"claude:a","sessions":[{"address":"agy:b","client":"agy","id":"b","name":"quiet-lantern-m2d7","unnamed":true,"title":"Fix the importer","state":"idle","wake":true,"headless":true,"addressable":true,"ambiguous":true,"cwd":"/work/app","model":"m","version":"1","pid":4242,"tmux_pane":"%3","parent":"claude:a","last_active_at":"2026-12-24T10:00:00.000Z","ended_at":"2026-12-24T11:00:00.000Z"}]}`},
		{&Status{}, `{"api":1,"version":"0.3.0","started_at":"2026-12-24T09:00:00.000Z","sessions":{"running":3,"listed":5},"formats":{"agy":"unsupported version","claude":"ok"},"updates":{"auto":true,"state":"current","latest":"0.3.0","checked_at":"2026-12-24T09:01:00.000Z","reason":"r","failed_version":"0.2.9","failed_reason":"f"},"web":{"list":true,"state":"off","hub_url":"https://hub.example","host_id":"host_1","last_report_at":null},"config_error":"c","storage_error":"s"}`},
		{&Log{}, `{"api":1,"messages":[` + message + `]}`},
		{&LaunchToken{}, `{"api":1,"token":"vn_launch_x","expires_at":"2026-12-24T11:00:00.000Z"}`},

		// Nothing to list is [], and a message to somebody else has no delivery id.
		{&HookResponse{}, `{"api":1,"registered":false,"peer":"","address":"","name":"","lease":"","messages":[],"more":0,"notices":[],"ask_wait":false}`},
		{&ShownRequest{}, `{"peer":"peer_1","lease":"b1","items":[],"notices":[]}`},
		{&Inbox{}, `{"api":1,"peer":"peer_1","lease":"","messages":[],"more":0}`},
		{&Thread{}, `{"api":1,"thread_id":"thr_1","messages":[` + strings.Replace(message, `"delivery_id":"dly_1",`, "", 1) + `],"next_after":null}`},
		{&SessionList{}, `{"api":1,"you":null,"sessions":[]}`},
		{&Log{}, `{"api":1,"messages":[]}`},
	} {
		d := json.NewDecoder(strings.NewReader(c.body))
		d.DisallowUnknownFields()
		if err := d.Decode(c.v); err != nil {
			t.Errorf("%T: %v", c.v, err)
			continue
		}
		got, err := json.Marshal(c.v)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != c.body {
			t.Errorf("%T\ngot  %s\nwant %s", c.v, got, c.body)
		}
	}
	for _, v := range []any{HookResponse{}, ShownRequest{}, Inbox{}, Thread{}, SessionList{}, Log{}, Status{}} {
		if got, err := json.Marshal(v); err != nil || strings.Contains(string(got), `s":null`) {
			t.Errorf("%T: a nil list or object must be empty: %s %v", v, got, err)
		}
	}
}
