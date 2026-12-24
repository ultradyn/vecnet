package oauth_test

import (
	"context"
	"crypto/x509"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/egress"
	"github.com/XertroV/vecnet/internal/mcpdiag"
	"github.com/XertroV/vecnet/internal/oauth"
	"github.com/XertroV/vecnet/internal/testhub"
)

// watchedHub is a test hub that reports, for each GET /oauth/authorize, when
// its request context ended and when its handler returned.
type watchedHub struct {
	*testhub.Env
	http           *http.Server
	left, returned chan struct{}
	before         atomic.Pointer[func()] // called before the hub gets the request
}

func startWatched(t *testing.T) *watchedHub {
	t.Helper()
	h := &watchedHub{left: make(chan struct{}, 64), returned: make(chan struct{}, 64)}
	h.Env = testhub.StartWithServer(t, nil, func(srv *http.Server) {
		h.http = srv
		next := srv.Handler
		srv.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet && r.URL.Path == "/oauth/authorize" {
				context.AfterFunc(r.Context(), func() { h.left <- struct{}{} })
				defer func() { h.returned <- struct{}{} }()
				if before := h.before.Load(); before != nil {
					(*before)()
				}
			}
			next.ServeHTTP(w, r)
		})
	})
	return h
}

// heldCIMD is a metadata server that names every path as a client. While held
// it answers nothing until release is closed; dropped reports a fetch the hub
// gave up on before that.
type heldCIMD struct {
	*httptest.Server
	hits             atomic.Int32
	held, gone       atomic.Bool
	arrived, dropped chan struct{}
	release          func()
}

func newHeldCIMD(t *testing.T, env *testhub.Env) *heldCIMD {
	t.Helper()
	release, released := context.WithCancel(context.Background())
	m := &heldCIMD{arrived: make(chan struct{}, 64), dropped: make(chan struct{}, 64), release: released}
	m.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.hits.Add(1)
		m.arrived <- struct{}{}
		if m.held.Load() {
			select {
			case <-release.Done():
			case <-r.Context().Done():
				m.dropped <- struct{}{}
				return
			}
		}
		if m.gone.Load() {
			http.NotFound(w, r)
			return
		}
		io.WriteString(w, `{"client_id":"`+m.URL+r.URL.Path+`","client_name":"Held","redirect_uris":["`+chatgptRedirect+`"]}`)
	}))
	t.Cleanup(m.Close)
	t.Cleanup(m.release) // runs first: Close waits for held requests
	pool := x509.NewCertPool()
	pool.AddCert(m.Certificate())
	env.OAuth.Egress = egress.Policy{AllowPrivate: true, RootCAs: pool}
	return m
}

func await(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(20 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// abandon opens the authorize page for b and closes the connection while the
// hub is fetching the client's document from m.
func abandon(t *testing.T, h *watchedHub, m *heldCIMD, b *browser) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.URL+"/oauth/authorize?"+b.query(verifierA).Encode(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if b.cookie != nil {
		req.AddCookie(b.cookie)
	}
	done := make(chan error, 1)
	go func() {
		resp, err := noFollow.Do(req)
		if err == nil {
			resp.Body.Close()
		}
		done <- err
	}()
	await(t, m.arrived, "the fetch")
	cancel()
	if err := <-done; err == nil {
		t.Fatal("the authorize request was answered before it was cancelled")
	}
	await(t, h.left, "the hub to see the caller leave")
}

// A caller who leaves while the hub fetches a client's document says nothing
// about that document, so the next user must still find the client known.
func TestAbandonedAuthorizeKeepsClientKnown(t *testing.T) {
	for name, stale := range map[string]bool{"no cached row": false, "a row older than an hour": true} {
		t.Run(name, func(t *testing.T) {
			h := startWatched(t)
			m := newHeldCIMD(t, h.Env)
			b := &browser{t: t, env: h.Env, client: m.URL + "/c.json", redirect: chatgptRedirect}
			fetches := int32(1)
			if stale {
				if resp, page := b.authorize(b.query(verifierA)); resp.StatusCode != http.StatusOK {
					t.Fatalf("first authorize: %d\n%s", resp.StatusCode, page)
				}
				await(t, m.arrived, "the first fetch")
				await(t, h.left, "the first request to end")
				await(t, h.returned, "the first handler")
				h.Now.Advance(time.Hour + time.Second)
				fetches++
			}
			m.held.Store(true)
			abandon(t, h, m, b)
			m.release()
			await(t, h.returned, "the abandoned handler")

			resp, page := b.authorize(b.query(verifierB))
			if resp.StatusCode != http.StatusOK || !strings.Contains(page, `name="link_code"`) {
				t.Fatalf("the next user: %d\n%s", resp.StatusCode, page)
			}
			if n := m.hits.Load(); n != fetches {
				t.Fatalf("fetches = %d, want %d: the abandoned one fills the cache", n, fetches)
			}
		})
	}
}

// A caller who left is no hub failure, and must not be recorded as one.
func TestAbandonedAuthorizeNotRecordedAsFailure(t *testing.T) {
	h := startWatched(t)
	m := newHeldCIMD(t, h.Env)
	b, _, _ := login(t, h.Env)
	await(t, h.left, "the login's request to end")
	await(t, h.returned, "the login's handler")
	m.held.Store(true)
	after := lastOAuthSequence()
	abandon(t, h, m, &browser{t: t, env: h.Env, client: m.URL + "/c.json", redirect: chatgptRedirect, cookie: b.cookie})
	m.release()
	await(t, h.returned, "the abandoned handler")
	n := 0
	for _, rec := range mcpdiag.Snapshot(mcpdiag.Filter{After: after}) {
		if rec.Kind != "oauth.authorize" {
			continue
		}
		n++
		if rec.Fields["outcome"] != "rejected" || rec.Fields["reason"] != "invalid_request" {
			t.Errorf("recorded as %v", rec.Fields)
		}
	}
	if n != 1 {
		t.Fatalf("oauth.authorize records = %d, want 1", n)
	}
}

// Leaving does not free a fetch slot: otherwise a stranger could open and drop
// requests to run any number of fetches at once.
func TestAbandonedFetchesKeepTheirSlots(t *testing.T) {
	h := startWatched(t)
	m := newHeldCIMD(t, h.Env)
	m.held.Store(true)
	for i := range oauth.CIMDMaxFetches {
		abandon(t, h, m, &browser{t: t, env: h.Env, client: fmt.Sprintf("%s/%d.json", m.URL, i), redirect: chatgptRedirect})
	}
	over := &browser{t: t, env: h.Env, client: m.URL + "/over.json", redirect: chatgptRedirect}
	resp, page := over.authorize(over.query(verifierA))
	wantDeadEnd(t, resp, page, "invalid_request")
	if n := m.hits.Load(); n != oauth.CIMDMaxFetches {
		t.Fatalf("fetches = %d, want %d", n, oauth.CIMDMaxFetches)
	}
	m.release()
	for range oauth.CIMDMaxFetches + 1 {
		await(t, h.returned, "a handler")
	}
	if resp, page := over.authorize(over.query(verifierA)); resp.StatusCode != http.StatusOK {
		t.Fatalf("after the slots freed: %d\n%s", resp.StatusCode, page)
	}
}

// Requests for one client share one fetch, so opening and dropping its page
// again and again holds one slot, and other clients stay reachable.
func TestOneFetchForEachClient(t *testing.T) {
	h := startWatched(t)
	m := newHeldCIMD(t, h.Env)
	slow := &browser{t: t, env: h.Env, client: m.URL + "/slow.json", redirect: chatgptRedirect}
	m.held.Store(true)
	abandon(t, h, m, slow)
	open := func(ctx context.Context) <-chan int {
		status := make(chan int, 1)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.URL+"/oauth/authorize?"+slow.query(verifierA).Encode(), nil)
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			resp, err := noFollow.Do(req)
			if err != nil {
				status <- 0
				return
			}
			resp.Body.Close()
			status <- resp.StatusCode
		}()
		return status
	}
	arrived := make(chan struct{}, 64)
	before := func() { arrived <- struct{}{} }
	h.before.Store(&before)
	for range oauth.CIMDMaxFetches {
		ctx, cancel := context.WithCancel(context.Background())
		status := open(ctx)
		await(t, arrived, "the next request")
		cancel()
		<-status
		await(t, h.left, "the hub to see the caller leave")
		await(t, h.returned, "the handler of a caller who left") // it does not wait for the fetch
	}
	waiting := open(context.Background())
	await(t, arrived, "the request that waits")

	m.held.Store(false)
	other := &browser{t: t, env: h.Env, client: m.URL + "/other.json", redirect: chatgptRedirect}
	if resp, page := other.authorize(other.query(verifierA)); resp.StatusCode != http.StatusOK {
		t.Fatalf("another client while one is slow: %d\n%s", resp.StatusCode, page)
	}
	m.release()
	if got := <-waiting; got != http.StatusOK {
		t.Fatalf("the caller who waited for the fetch got %d, want 200", got)
	}
	if n := m.hits.Load(); n != 2 {
		t.Fatalf("fetches = %d, want one for each client", n)
	}
}

// Everyone who waited for a fetch that failed gets its answer, without another
// fetch.
func TestWaitersShareAFailedFetch(t *testing.T) {
	h := startWatched(t)
	m := newHeldCIMD(t, h.Env)
	b := &browser{t: t, env: h.Env, client: m.URL + "/c.json", redirect: chatgptRedirect}
	m.held.Store(true)
	m.gone.Store(true)
	const callers = 4
	arrived, status := make(chan struct{}, callers), make(chan int, callers)
	before := func() { arrived <- struct{}{} }
	h.before.Store(&before)
	for range callers {
		go func() {
			resp, err := noFollow.Get(h.URL + "/oauth/authorize?" + b.query(verifierA).Encode())
			if err != nil {
				status <- 0
				return
			}
			resp.Body.Close()
			status <- resp.StatusCode
		}()
		await(t, arrived, "a request")
	}
	await(t, m.arrived, "the fetch")
	m.release()
	for range callers {
		if got := <-status; got != http.StatusBadRequest {
			t.Errorf("status = %d, want 400", got)
		}
	}
	if n := m.hits.Load(); n != 1 {
		t.Fatalf("fetches = %d, want 1", n)
	}
}

// The hook that ends abandoned fetches is in place before the first fetch, so a
// stop that begins just before that fetch does not wait for it either.
func TestShutdownBeforeFirstFetchEndsIt(t *testing.T) {
	h := startWatched(t)
	m := newHeldCIMD(t, h.Env)
	m.held.Store(true)
	resp, err := http.Get(h.URL + "/.well-known/oauth-authorization-server")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	stopping := make(chan struct{})
	h.http.RegisterOnShutdown(func() { close(stopping) })
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	stopped := make(chan error, 1)
	before := func() {
		go func() { stopped <- h.http.Shutdown(ctx) }()
		<-stopping
	}
	h.before.Store(&before)
	abandon(t, h, m, &browser{t: t, env: h.Env, client: m.URL + "/c.json", redirect: chatgptRedirect})
	await(t, m.dropped, "the hub to drop the fetch")
	if err := <-stopped; err != nil {
		t.Fatal(err)
	}
}

// A stop does not wait for a fetch nobody is waiting for.
func TestShutdownEndsAbandonedFetch(t *testing.T) {
	h := startWatched(t)
	m := newHeldCIMD(t, h.Env)
	m.held.Store(true)
	abandon(t, h, m, &browser{t: t, env: h.Env, client: m.URL + "/c.json", redirect: chatgptRedirect})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := h.http.Shutdown(ctx); err != nil {
		t.Fatalf("shutdown waited for an abandoned fetch: %v", err)
	}
	await(t, m.dropped, "the hub to drop the fetch")
}

// A user who is still waiting when a stop begins gets the page within the
// grace period, as any other request does.
func TestShutdownLetsAWaitedFetchFinish(t *testing.T) {
	h := startWatched(t)
	m := newHeldCIMD(t, h.Env)
	m.held.Store(true)
	b := &browser{t: t, env: h.Env, client: m.URL + "/c.json", redirect: chatgptRedirect}
	status := make(chan int, 1)
	go func() {
		resp, err := noFollow.Get(h.URL + "/oauth/authorize?" + b.query(verifierA).Encode())
		if err != nil {
			status <- 0
			return
		}
		resp.Body.Close()
		status <- resp.StatusCode
	}()
	await(t, m.arrived, "the fetch")
	stopping := make(chan struct{})
	h.http.RegisterOnShutdown(func() { close(stopping) })
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	stopped := make(chan error, 1)
	go func() { stopped <- h.http.Shutdown(ctx) }()
	await(t, stopping, "the stop to begin")
	select {
	case <-m.dropped:
		t.Fatal("the stop cut off a fetch its caller was waiting for")
	case <-time.After(100 * time.Millisecond):
	}
	m.release()
	if got := <-status; got != http.StatusOK {
		t.Fatalf("status = %d, want 200", got)
	}
	if err := <-stopped; err != nil {
		t.Fatal(err)
	}
}

// A refresh that fails does not fall back to the stale row, which could keep a
// redirect URI the client has withdrawn.
func TestStaleClientNotServedWhenRefreshFails(t *testing.T) {
	h := startWatched(t)
	m := newHeldCIMD(t, h.Env)
	b := &browser{t: t, env: h.Env, client: m.URL + "/c.json", redirect: chatgptRedirect}
	if resp, page := b.authorize(b.query(verifierA)); resp.StatusCode != http.StatusOK {
		t.Fatalf("first authorize: %d\n%s", resp.StatusCode, page)
	}
	m.gone.Store(true)
	h.Now.Advance(time.Hour + time.Second)
	resp, page := b.authorize(b.query(verifierA))
	wantDeadEnd(t, resp, page, "invalid_request")
}
