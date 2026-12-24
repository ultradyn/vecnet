package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/url"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// stalledBody sends its text, then nothing until the request ends.
type stalledBody struct {
	ctx  context.Context
	text *strings.Reader
}

func (b stalledBody) Read(p []byte) (int, error) {
	if b.text.Len() > 0 {
		return b.text.Read(p)
	}
	<-b.ctx.Done()
	return 0, b.ctx.Err()
}
func (stalledBody) Close() error { return nil }

// stalledHub replaces the default transport with a hub that accepts every
// request and then stops, before the headers or inside the body.
func stalledHub(t *testing.T, inBody bool) *[]string {
	t.Helper()
	var calls []string
	old := http.DefaultTransport
	http.DefaultTransport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls = append(calls, r.Method+" "+r.URL.Path)
		if inBody {
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: stalledBody{r.Context(), strings.NewReader(`{"`)}, Request: r}, nil
		}
		<-r.Context().Done()
		return nil, r.Context().Err()
	})
	t.Cleanup(func() { http.DefaultTransport = old })
	return &calls
}

func TestRequestDeadlineIsANetworkError(t *testing.T) {
	for _, where := range []string{"headers", "body"} {
		for _, args := range [][]string{{"peers"}, {"--json", "prefs", "list"}, {"route", "stats", t3StatsPeer}} {
			t.Run(where+" "+strings.Join(args, " "), func(t *testing.T) {
				_, env := pinTestEnv(t, "[profiles.p]\nhub=\"https://hub.example\"\nsecret=\"vn_operator_synthetic\"\nhub_pubkey=\"ed25519:test\"\n")
				synctest.Test(t, func(t *testing.T) {
					calls := stalledHub(t, where == "body")
					start := time.Now()
					// Run would start signal handling, which cannot happen in a bubble.
					var stdout, stderr bytes.Buffer
					code := RunContext(t.Context(), args, strings.NewReader(""), &stdout, &stderr, env)
					out, errs := stdout.String(), stderr.String()
					if took := time.Since(start); took != requestTimeout || len(*calls) != 1 {
						t.Fatalf("took %s with requests %v, want one request of %s", took, *calls, requestTimeout)
					}
					if code != exitNetwork {
						t.Errorf("exit %d, want %d\n%s%s", code, exitNetwork, out, errs)
					}
					if args[0] != "--json" {
						if !strings.Contains(errs, "network: ") || !strings.Contains(errs, "timed out") {
							t.Errorf("stderr %q does not say that the network request timed out", errs)
						}
						return
					}
					var got struct {
						Error struct{ Code, Message string } `json:"error"`
					}
					if err := json.Unmarshal([]byte(out), &got); err != nil || got.Error.Code != "network" || !strings.Contains(got.Error.Message, "timed out") {
						t.Errorf("error output %q (%v)", out, err)
					}
				})
			})
		}
	}
}

func TestCanceledRequestIsNotANetworkError(t *testing.T) {
	for _, http2 := range []bool{false, true} {
		for _, inBody := range []bool{false, true} {
			t.Run(fmt.Sprintf("http2=%v in body=%v", http2, inBody), func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				// The hub stays silent until the client has returned. One that ended
				// its response on the disconnect could still complete it in time.
				returned := make(chan struct{})
				srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if inBody {
						io.WriteString(w, `{"`)
						w.(http.Flusher).Flush()
					} else {
						cancel()
					}
					<-returned
				}))
				srv.EnableHTTP2 = http2
				srv.StartTLS()
				defer srv.Close()
				c := newClient(srv.URL, "")
				c.hc.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
					resp, err := srv.Client().Transport.RoundTrip(r)
					if err == nil {
						cancel() // the headers arrived
					}
					return resp, err
				})
				err := c.do(ctx, http.MethodGet, "/v1/peers", nil, nil, nil)
				close(returned)
				var ne *netError
				if !errors.Is(err, context.Canceled) || errors.As(err, &ne) {
					t.Fatalf("error %T %v, want the bare cancellation", err, err)
				}
			})
		}
	}
}

// Ctrl-C ends a preferences request the same way before and inside the answer.
func TestPrefsInterruptedRequest(t *testing.T) {
	for _, inBody := range []bool{false, true} {
		t.Run(fmt.Sprintf("in body=%v", inBody), func(t *testing.T) {
			_, env := pinTestEnv(t, "[profiles.p]\nhub=\"https://hub.example\"\nsecret=\"vn_operator_synthetic\"\nhub_pubkey=\"ed25519:test\"\n")
			synctest.Test(t, func(t *testing.T) {
				stalledHub(t, inBody)
				ctx, cancel := context.WithCancel(t.Context())
				var stdout, stderr bytes.Buffer
				done := make(chan int, 1)
				go func() {
					done <- RunContext(ctx, []string{"--json", "prefs", "list"}, strings.NewReader(""), &stdout, &stderr, env)
				}()
				synctest.Wait() // the hub has stalled
				cancel()
				code := <-done
				var got struct {
					Error struct{ Code, Message string } `json:"error"`
				}
				if err := json.Unmarshal(stdout.Bytes(), &got); err != nil || code != exitUsage || got.Error.Code != "interrupted" || got.Error.Message != "interrupted" {
					t.Fatalf("exit %d %q (%v), want %d and code interrupted", code, stdout.String(), err, exitUsage)
				}
			})
		})
	}
}

// A send that used up its deadline is not repeated, and may be stored.
func TestSendDeadlineGivesTheKey(t *testing.T) {
	for _, connected := range []bool{false, true} {
		t.Run(fmt.Sprintf("connected=%v", connected), func(t *testing.T) {
			_, env := pinTestEnv(t, "[profiles.p]\nhub=\"https://hub.example\"\nsecret=\"vn_peer_synthetic\"\nhub_pubkey=\"ed25519:test\"\n")
			synctest.Test(t, func(t *testing.T) {
				calls := stalledHub(t, false)
				stalled := http.DefaultTransport
				http.DefaultTransport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
					if trace := httptrace.ContextClientTrace(r.Context()); connected && trace != nil {
						trace.GotConn(httptrace.GotConnInfo{})
					}
					return stalled.RoundTrip(r)
				})
				var stdout, stderr bytes.Buffer
				code := RunContext(t.Context(), []string{"send", "peer_00000000000000000000000002", "text", "--hold", "--idempotency-key", "my-key"}, strings.NewReader(""), &stdout, &stderr, env)
				if code != exitNetwork || len(*calls) != 1 || strings.Contains(stderr.String(), "--idempotency-key 'my-key'") != connected {
					t.Fatalf("exit %d after %v: %q", code, *calls, stderr.String())
				}
			})
		})
	}
}

func TestAgentSubmitRetriesConnectTimeoutsOnly(t *testing.T) {
	for _, inBody := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			calls := stalledHub(t, inBody)
			err := newClient("https://hub.example", "").do(t.Context(), http.MethodPost, "/v1/admin/agents", nil, map[string]string{}, nil)
			if err == nil || retryAgent(err) || !ambiguousAgentSubmit(err) || len(*calls) != 1 {
				t.Errorf("stall in body=%v: error %v is submitted again or gives no recovery instructions", inBody, err)
			}
		})
	}

	// A dial timeout also matches context.DeadlineExceeded, but it sent nothing.
	_, dialErr := (&net.Dialer{Deadline: time.Now().Add(-time.Second)}).Dial("tcp", "127.0.0.1:1")
	if !errors.Is(dialErr, context.DeadlineExceeded) {
		t.Fatalf("dial error %v is not a timeout", dialErr)
	}
	old := http.DefaultTransport
	http.DefaultTransport = roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, dialErr })
	defer func() { http.DefaultTransport = old }()
	err := newClient("https://hub.example", "").do(t.Context(), http.MethodPost, "/v1/admin/agents", nil, map[string]string{}, nil)
	var ue *url.Error
	if !errors.As(err, &ue) || !retryAgent(err) {
		t.Errorf("connect timeout %v is not retried", err)
	}
}
