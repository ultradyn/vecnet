package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/XertroV/vecnet/internal/clientproc"
	"github.com/XertroV/vecnet/internal/localapi"
	"github.com/XertroV/vecnet/internal/platform"
)

// exitWake is the exit code of `vecnet local waiter` for a wake. The shell around
// it turns 42 into the 2 that wakes Claude, and everything else into 0.
const exitWake = 42

// wakeError is the only error that gives exitWake.
type wakeError struct{}

func (wakeError) Error() string { return localapi.TextWake }

// localWaiterRefusals is how often the hub may refuse a credential that stays the same.
const localWaiterRefusals = 3

// Seams for tests.
var (
	localWaiterStdin    = 5 * time.Second // for the payload
	localWaiterStop     = 5 * time.Second // to tell the hub of the end of a turn; nobody waits for that
	localWaiterRetry    = time.Second     // the first pause between two attempts; it doubles
	localWaiterMaxRetry = 30 * time.Second
	localWaiterPause    = time.After
	localWaiterExit     = clientproc.Tree.WaitExit
)

// localWaiter runs `vecnet local waiter`: it stays until a message is there for the
// Claude session that started it. The error is a wakeError or nil, because Claude
// takes any other failure of a waiter for something to tell its user.
func (a *app) localWaiter(args []string) (err error) {
	defer func() { _ = recover() }()
	hookCatchSIGPIPE()
	worker, exit := hookWorker, localWaiterExit // read once: a goroutine can outlive this call
	o, err := parseFlags("local waiter", args, map[string]flagKind{"client": strFlag})
	if err != nil || len(o.pos) != 0 || o.str("client") != localapi.ClientClaude {
		return nil
	}
	ctx, cancel := waiterSignals(a.ctx)
	defer cancel()
	ended := make(chan bool, 3) // whether to wake; one for each call of run
	// The first goroutine that ends, also by a panic, ends the command.
	run := func(f func() (wake bool)) {
		end := worker()
		go func() {
			defer end()
			wake := false
			defer func() { _ = recover(); ended <- wake }()
			wake = f()
		}()
	}
	limit := time.AfterFunc(localWaiterStdin, cancel)
	run(func() bool {
		raw, ok := a.localHookStdin()
		return limit.Stop() && ok && a.localWait(ctx, raw, func(id clientproc.ID) {
			run(func() bool { _ = exit(localHubTree, ctx, id); return false })
		})
	})
	select {
	case wake := <-ended:
		if wake {
			return wakeError{}
		}
	case <-ctx.Done():
	}
	return nil
}

// localWait asks the hub until the session is to be woken. It returns false when
// there is nothing to wait for. watch ends the command when a process exits.
func (a *app) localWait(ctx context.Context, raw []byte, watch func(clientproc.ID)) (wake bool) {
	req, ok := localHookRequest(localapi.ClientClaude, "", raw, a.getenv)
	if !ok || a.getenv(localapi.EnvOptOut) == "0" {
		return false
	}
	p, err := a.localPaths()
	if err != nil || !localInstalled(p) {
		return false
	}
	shell, ok := localHubTree.ID(localHubTree.Parent(os.Getpid()))
	if !ok {
		return false
	}
	client, _, ok := localHubTree.Nearest(shell.PID, localapi.ClientClaude)
	if !ok || !localWaits(client.PID) {
		return false
	}
	watch(shell)
	watch(client)
	unlock, ok := localWaiterLock(p.Waiters, client)
	if !ok {
		if req.Event == "stop" { // the hub cannot learn it from the waiter that has the lock
			ctx, cancel := context.WithTimeout(ctx, localWaiterStop)
			defer cancel()
			if c, err := localapi.Dial(p); err == nil {
				_ = c.Do(ctx, http.MethodPost, "/v1/local/hook", localapi.CallerNone, req, nil)
			}
		}
		return false
	}
	defer unlock()

	pause := localWaiterRetry
	var refused []byte // the credential that the hub refused last
	refusals := 0
	for {
		began := time.Now()
		credential, _ := os.ReadFile(p.Credential)
		var resp localapi.WaitResponse
		c, err := localapi.Dial(p)
		if err == nil {
			err = c.Do(ctx, http.MethodPost, "/v1/local/waiter", localapi.CallerNone, req, &resp)
		}
		var answer *localapi.Error
		switch {
		case ctx.Err() != nil:
			return false
		case err == nil && resp.Result == localapi.WaitWake:
			return true
		case err == nil && resp.Result == localapi.WaitNotNeeded:
			return false
		case err == nil: // the hub restarts
			refusals = 0
			pause = min(max(time.Duration(resp.RetryMS)*time.Millisecond, localWaiterRetry), localWaiterMaxRetry)
		case errors.As(err, &answer) && answer.Code == localapi.CodeAPIUnsupported && !answer.HubTooOld():
			return false // that does not change, and the waiter of a newer vecnet needs the lock
		case errors.As(err, &answer) && answer.Status == http.StatusUnauthorized:
			if !bytes.Equal(credential, refused) { // enable has just replaced it
				refused, refusals = credential, 0
			}
			if refusals++; refusals == localWaiterRefusals {
				return false
			}
		case time.Since(began) > localWaiterMaxRetry: // the connection had been good
			pause = localWaiterRetry
		}
		select {
		case <-localWaiterPause(pause):
		case <-ctx.Done():
			return false
		}
		pause = min(2*pause, localWaiterMaxRetry)
		if !localInstalled(p) {
			return false
		}
		// The payload is old by now. With its event, the hub would take the session
		// back to an id from before a /clear.
		req = localapi.HookRequest{Client: req.Client, Event: "stop", SessionID: req.SessionID, ClientDir: req.ClientDir, Retry: true}
	}
}

// localWaits reports whether Claude process pid is one to wait for. Claude waits
// for its waiters at the end if nobody sits in front of it. No flag says so when
// its output goes to a file or a pipe.
func localWaits(pid int) bool {
	l, err := localHubTree.Launch(pid, localapi.ClientClaude)
	return err == nil && !l.Headless && !l.Unattended && l.AgentID == "" && localHubTree.StdoutIsTerminal(pid)
}

// localInstalled reports whether `vecnet local enable` has run, and `disable` has
// not since.
func localInstalled(p localapi.Paths) bool {
	var install struct {
		Disabled bool `json:"disabled"`
	}
	raw, err := os.ReadFile(p.Install)
	return err == nil && json.Unmarshal(raw, &install) == nil && !install.Disabled
}

// localWaiterLock makes this the only waiter of client, until unlock or the end of
// this process. It removes the lock files of clients that are gone.
func localWaiterLock(dir string, client clientproc.ID) (unlock func(), ok bool) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, false
	}
	f, err := os.OpenFile(filepath.Join(dir, fmt.Sprintf("%d-%s.lock", client.PID, client.Start)), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, false
	}
	if ok, err := platform.TryLock(f); err != nil || !ok {
		f.Close()
		return nil, false
	}
	files, _ := os.ReadDir(dir)
	for _, file := range files {
		name, isLock := strings.CutSuffix(file.Name(), ".lock")
		number, start, _ := strings.Cut(name, "-")
		pid, err := strconv.Atoi(number)
		if isLock && err == nil && !localHubTree.Alive(clientproc.ID{PID: pid, Start: start, Boot: client.Boot}) {
			_ = os.Remove(filepath.Join(dir, file.Name()))
		}
	}
	return func() { f.Close() }, true
}
