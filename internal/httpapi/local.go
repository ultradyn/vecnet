package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/XertroV/vecnet/internal/auth"
	"github.com/XertroV/vecnet/internal/hub"
	"github.com/XertroV/vecnet/internal/localapi"
	"github.com/XertroV/vecnet/internal/localhub"
	"github.com/XertroV/vecnet/internal/localsock"
)

// localRecordTime is how long a request that records something may take, also
// after its client has left. A hook gives up after 300 ms.
const localRecordTime = 5 * time.Second

// localBodyTime is how long a client may take to send its body. Together with
// localRecordTime it is shorter than the time that a stop of the hub waits.
const localBodyTime = 3 * time.Second

// LocalDeps are what the local hub's handler works with.
type LocalDeps struct {
	Hub     *hub.Hub
	Local   *localhub.Service
	Machine string          // the machine principal, whose credential all clients use
	Stop    <-chan struct{} // closed when the server begins to shut down
	Drain   *Drain          // announces that before Stop closes
}

// local serves section 5 of
// docs/superpowers/specs/2026-12-24-local-sessions-interfaces.md.
type local struct {
	LocalDeps
	known atomic.Pointer[string] // the hash of the credential, once it was used
}

// NewLocal is the local hub's handler. It serves nothing of New. The requests
// must come through localsock, which knows the calling process.
func NewLocal(d LocalDeps) http.Handler {
	l := &local{LocalDeps: d}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/local/hook", l.hook)
	mux.HandleFunc("POST /v1/local/shown", l.shown)
	mux.HandleFunc("POST /v1/local/exclude", l.exclude)
	mux.HandleFunc("POST /v1/local/waiter", l.waiter)
	mux.HandleFunc("POST /v1/local/wait", l.wait)
	mux.HandleFunc("GET /v1/local/whoami", l.caller(l.whoami))
	mux.HandleFunc("POST /v1/local/send", l.caller(l.send))
	mux.HandleFunc("POST /v1/local/reply", l.caller(l.reply))
	mux.HandleFunc("GET /v1/local/inbox", l.caller(l.inbox))
	mux.HandleFunc("GET /v1/local/thread", l.caller(l.thread))
	mux.HandleFunc("POST /v1/local/launch-token", l.caller(l.launchToken))
	mux.HandleFunc("GET /v1/local/sessions", l.sessions)
	mux.HandleFunc("GET /v1/local/status", l.status)
	mux.HandleFunc("GET /v1/local/log", l.log)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, errLocalNotFound())
	})
	return l.checked(mux)
}

// NewLocalServer is the server for NewLocal's handler. It leaves all requests
// to it, also "OPTIONS *".
func NewLocalServer(d LocalDeps) *http.Server {
	srv := &http.Server{Handler: NewLocal(d), ConnContext: localsock.ConnContext, DisableGeneralOptionsHandler: true}
	ConfigureServer(srv)
	return srv
}

// checked refuses a request without the credential, then one of a client that is
// too old or too new. It limits the body.
func (l *local) checked(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, MaxBodyBytes)
		// A refusal can come before the body is read. If the server then closed the
		// connection, a client that still writes would lose the answer. At the limit
		// the server itself waits for such a client.
		defer func() {
			_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(localBodyTime))
			_, _ = io.Copy(io.Discard, r.Body)
		}()
		if err := l.authenticate(r); err != nil {
			localFailed(w, r, err)
			return
		}
		// Without a number it is 0. One that is too large for an int is the largest.
		if api, _ := strconv.Atoi(r.Header.Get(localapi.HeaderAPI)); api < localapi.MinAPI || api > localapi.API {
			text := localapi.TextClientTooOld
			if api > localapi.API {
				text = localapi.TextHubTooOld
			}
			e := hub.E(http.StatusConflict, localapi.CodeAPIUnsupported, text)
			e.Details["min"], e.Details["max"] = localapi.MinAPI, localapi.API
			writeError(w, e)
			return
		}
		// The mux would redirect the first kind and answer "*" with 400.
		if path.Clean("/"+r.URL.Path) != r.URL.Path {
			writeError(w, errLocalNotFound())
			return
		}
		next.ServeHTTP(w, r)
	})
}

func errLocalNotFound() error {
	return hub.E(http.StatusNotFound, localapi.CodeNotFound, "no such endpoint")
}

// authenticate asks the database only until it has seen the credential, which
// never changes while the hub serves. When all connections are busy, a hook's
// process can be gone before one is free, and nobody could tell its session.
func (l *local) authenticate(r *http.Request) error {
	secret := bearer(r)
	hash := auth.HashSecret(secret)
	if known := l.known.Load(); known != nil && *known == hash {
		return nil
	}
	c, err := l.Hub.Auth.Resolve(r.Context(), secret)
	if err != nil {
		return err
	}
	if c.Kind != "principal" || c.PrincipalID != l.Machine {
		return auth.ErrUnauthenticated
	}
	l.known.Store(&hash)
	return nil
}

// caller finds the session that a request is for, before its body is read.
func (l *local) caller(next func(http.ResponseWriter, *http.Request, localhub.Caller)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		c, err := l.resolve(r)
		if err == nil && c.Hidden {
			err = hub.E(http.StatusConflict, localapi.CodeHiddenConversation, localapi.TextHiddenConversation)
		}
		if err != nil {
			localFailed(w, r, err)
			return
		}
		next(w, r, c)
	}
}

func (l *local) resolve(r *http.Request) (localhub.Caller, error) {
	return l.Local.Caller(r.Context(), localsock.PeerPID(r.Context()), localapi.Caller(r.Header.Get(localapi.HeaderCaller)))
}

// localFailed is writeError, except that a client that has left is no error. It
// answers all the same: the context also ends when a client closes only its
// sending side, and that one still reads.
func localFailed(w http.ResponseWriter, r *http.Request, err error) {
	writeErrorFor(r.Context(), w, err)
}

// localAnswer writes v, or err.
func localAnswer(w http.ResponseWriter, r *http.Request, v any, err error) {
	if err != nil {
		localFailed(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

// readLocal decodes the body into in. It ignores unknown fields: the client can
// be newer than the hub.
func readLocal(w http.ResponseWriter, r *http.Request, in any) error {
	// net/http lifts the deadline once it has the whole body. One that passed
	// later would end the request's context.
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(localBodyTime))
	raw, err := io.ReadAll(r.Body)
	var tooLong *http.MaxBytesError
	if errors.As(err, &tooLong) {
		return err
	}
	if err != nil {
		return hub.E(http.StatusBadRequest, localapi.CodeInvalidBody, "the body did not arrive in full")
	}
	if err := json.Unmarshal(raw, in); err != nil {
		return hub.E(http.StatusBadRequest, localapi.CodeInvalidBody, "the body is not JSON, or a field has the wrong type")
	}
	return nil
}

// record runs f for a request that has to be finished once it is accepted, and
// answers a failure.
func (l *local) record(w http.ResponseWriter, r *http.Request, in any, f func(ctx context.Context) error) {
	if err := readLocal(w, r, in); err != nil {
		writeError(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), localRecordTime)
	defer cancel()
	if err := f(ctx); err != nil {
		writeError(w, err)
	}
}

func (l *local) hook(w http.ResponseWriter, r *http.Request) {
	var in localapi.HookRequest
	l.record(w, r, &in, func(ctx context.Context) error {
		resp, err := l.Local.Hook(ctx, localsock.PeerPID(ctx), in)
		if err != nil {
			return err
		}
		writeJSON(w, http.StatusOK, resp)
		// Writing to a socket that the client has closed fails at once. Nobody has
		// seen the messages then, so the next hook may show them. A report without
		// items only gives the lease back, which cannot fail.
		if http.NewResponseController(w).Flush() != nil && resp.Lease != "" {
			_ = l.Local.Shown(ctx, localapi.ShownRequest{Peer: resp.Peer, Lease: resp.Lease})
		}
		return nil
	})
}

func (l *local) shown(w http.ResponseWriter, r *http.Request) {
	var in localapi.ShownRequest
	l.record(w, r, &in, func(ctx context.Context) error {
		if err := l.Local.Shown(ctx, in); err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	})
}

func (l *local) exclude(w http.ResponseWriter, r *http.Request) {
	var in localapi.ExcludeRequest
	l.record(w, r, &in, func(ctx context.Context) error {
		if err := l.Local.Exclude(ctx, localsock.PeerPID(ctx), in); err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	})
}

// waiter holds the request until its session is to be woken. What the waiter has to
// record is finished as in record.
func (l *local) waiter(w http.ResponseWriter, r *http.Request) {
	var in localapi.HookRequest
	if err := readLocal(w, r, &in); err != nil {
		writeError(w, err)
		return
	}
	l.park(w, r, func(ctx context.Context) (localapi.WaitResponse, error) {
		return l.Local.Waiter(ctx, localsock.PeerPID(ctx), in)
	})
}

// wait holds the request of a vecnet_wait, also for a hidden conversation, whose user
// may come back to it.
func (l *local) wait(w http.ResponseWriter, r *http.Request) {
	c, err := l.resolve(r)
	if err == nil && !strings.HasPrefix(r.Header.Get(localapi.HeaderCaller), "mcp agy ") {
		e := hub.E(http.StatusUnprocessableEntity, localapi.CodeInvalidValue, "only a tool call of agy can wait")
		e.Details["field"] = localapi.HeaderCaller
		err = e
	}
	if err == nil {
		err = readLocal(w, r, new(struct{}))
	}
	if err != nil {
		localFailed(w, r, err)
		return
	}
	l.park(w, r, func(ctx context.Context) (localapi.WaitResponse, error) { return l.Local.Wait(ctx, c) })
}

// park answers with the result of f, which can take days. The body must have been
// read.
func (l *local) park(w http.ResponseWriter, r *http.Request, f func(ctx context.Context) (localapi.WaitResponse, error)) {
	// A stop of the hub waits until those that have joined have their answer.
	_, done := l.Drain.join()
	defer done()
	rc := http.NewResponseController(w)
	holdOpen(rc, time.Time{})
	defer drainWritesOnStop(rc, l.Stop)()
	resp, err := f(r.Context())
	localAnswer(w, r, resp, err)
}

func (l *local) whoami(w http.ResponseWriter, r *http.Request, c localhub.Caller) {
	who, err := l.Local.Whoami(r.Context(), c)
	localAnswer(w, r, who, err)
}

func (l *local) send(w http.ResponseWriter, r *http.Request, c localhub.Caller) {
	var in localapi.SendRequest
	if err := readLocal(w, r, &in); err != nil {
		localFailed(w, r, err)
		return
	}
	sent, err := l.Local.Send(r.Context(), c, in)
	localAnswer(w, r, sent, err)
}

func (l *local) reply(w http.ResponseWriter, r *http.Request, c localhub.Caller) {
	var in localapi.ReplyRequest
	if err := readLocal(w, r, &in); err != nil {
		localFailed(w, r, err)
		return
	}
	sent, err := l.Local.Reply(r.Context(), c, in)
	localAnswer(w, r, sent, err)
}

func (l *local) inbox(w http.ResponseWriter, r *http.Request, c localhub.Caller) {
	box, err := l.Local.Inbox(r.Context(), c)
	localAnswer(w, r, box, err)
}

func (l *local) thread(w http.ResponseWriter, r *http.Request, c localhub.Caller) {
	q := r.URL.Query()
	page, err := l.Local.Thread(r.Context(), c, q.Get("id"), q.Get("after"))
	localAnswer(w, r, page, err)
}

func (l *local) launchToken(w http.ResponseWriter, r *http.Request, c localhub.Caller) {
	if err := readLocal(w, r, new(struct{})); err != nil {
		localFailed(w, r, err)
		return
	}
	tok, err := l.Local.LaunchToken(r.Context(), c)
	localAnswer(w, r, tok, err)
}

// optedOut reports whether err, that of resolve, says that the caller takes no part.
func optedOut(err error) bool {
	var refused *hub.APIError
	return errors.As(err, &refused) && refused.Code == localapi.CodeOptedOut
}

// sessions and log also answer a caller that they cannot place, but none that opted out.
func (l *local) sessions(w http.ResponseWriter, r *http.Request) {
	list := localapi.SessionList{API: localapi.API}
	c, err := l.resolve(r)
	if optedOut(err) {
		localFailed(w, r, err)
		return
	}
	if err == nil && !c.Hidden {
		list.You = new(localapi.Address(c.Client, c.SessionID))
	}
	list.Sessions, err = l.Local.Sessions(r.Context(), r.URL.Query().Get("all") == "1")
	localAnswer(w, r, list, err)
}

func (l *local) status(w http.ResponseWriter, r *http.Request) {
	status, err := l.Local.Status(r.Context())
	localAnswer(w, r, status, err)
}

func (l *local) log(w http.ResponseWriter, r *http.Request) {
	if _, err := l.resolve(r); optedOut(err) {
		localFailed(w, r, err)
		return
	}
	limit, err := queryLimit(r)
	if err != nil {
		localFailed(w, r, err)
		return
	}
	messages, err := l.Local.Log(r.Context(), limit)
	localAnswer(w, r, localapi.Log{API: localapi.API, Messages: messages}, err)
}
