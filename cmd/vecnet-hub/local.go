package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/XertroV/vecnet/internal/auth"
	"github.com/XertroV/vecnet/internal/buildinfo"
	"github.com/XertroV/vecnet/internal/httpapi"
	"github.com/XertroV/vecnet/internal/hub"
	"github.com/XertroV/vecnet/internal/localapi"
	"github.com/XertroV/vecnet/internal/localhub"
	"github.com/XertroV/vecnet/internal/localsock"
	"github.com/XertroV/vecnet/internal/platform"
	"github.com/XertroV/vecnet/internal/selfupdate"
	"github.com/XertroV/vecnet/internal/store"
)

// metaLocalVersion is the meta row with the version of the last local hub that
// used the database.
const metaLocalVersion = "local_version"

// localNPMStopGrace is how long npm has to put the old package back when the hub stops.
// With the hub's own checks after it, that fits in the 90 s of the hub's unit.
const localNPMStopGrace = 60 * time.Second

// checkLocalArgs refuses everything beside --local: a local hub has one place
// for its files, one socket and no operator.
func checkLocalArgs(flags *flag.FlagSet) error {
	var others []string
	flags.Visit(func(f *flag.Flag) {
		if f.Name != "local" {
			others = append(others, "--"+f.Name)
		}
	})
	if flags.NArg() > 0 {
		others = append(others, flags.Arg(0))
	}
	if len(others) > 0 {
		return fmt.Errorf("--local cannot be combined with %s; run vecnet-hub --local alone", strings.Join(others, ", "))
	}
	return nil
}

// serveLocal runs the local hub of the user with this home directory until ctx
// ends or an update asks for a restart. Of cfg it uses only Tree and UpdateSetup.
func serveLocal(ctx context.Context, home string, cfg serveConfig, stdout io.Writer) error {
	if testServeHook != nil {
		if err := testServeHook(&cfg); err != nil {
			return err
		}
	}
	if runtime.GOOS != "linux" {
		return errors.New(localapi.TextNeedsLinux)
	}
	p, err := localapi.PathsFor(home)
	if err != nil {
		return err
	}
	if _, err := storePath(p.Dir); err != nil {
		return err
	}
	unlock, err := lockLocal(p.Lock)
	if err != nil {
		return err
	}
	defer unlock()

	version := buildinfo.Current().Version
	newer := localhub.Starting(p, version)
	h, machine, err := openLocalHub(ctx, p, newer)
	if ctx.Err() == context.Canceled && (err == nil || errors.Is(err, context.Canceled)) {
		if h != nil {
			h.DB.Close()
		}
		return nil // stopped before it was ready
	}
	if err != nil {
		why := ""
		if err = damaged(p.DB, version, newer, err); errors.As(err, new(*databaseError)) {
			why = err.Error()
		}
		localhub.Opened(p, version, why)
		return err
	}
	defer h.DB.Close()
	localhub.Opened(p, version, "")

	// This hub has the lock, so a socket that is there belongs to one that crashed.
	if err := os.Remove(p.Socket); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove the old socket: %w", err)
	}
	ln, err := localsock.Listen(p.Socket, os.Getuid())
	if err != nil {
		return err
	}
	defer ln.Close()

	stop := make(chan struct{})
	closeStop := sync.OnceFunc(func() { close(stop) })
	defer closeStop()
	drain := httpapi.NewDrain()
	restart := make(chan struct{})
	update := newLocalUpdateService(cfg, sync.OnceFunc(func() { close(restart) }))
	service := localhub.New(localhub.Options{
		Hub: h, Machine: machine, Paths: p, Tree: cfg.Tree, Version: version, Stop: drain.C(),
		Update: update, Sibling: localSibling(),
	})
	srv := httpapi.NewLocalServer(httpapi.LocalDeps{Hub: h, Local: service, Machine: machine, Stop: stop, Drain: drain})
	srv.RegisterOnShutdown(closeStop)

	failed := make(chan error, 1)
	go func() { failed <- srv.Serve(ln) }()
	// Run begins with the deletion of old messages, which can take long.
	bgCtx, bgCancel := context.WithCancel(context.Background())
	var bg sync.WaitGroup
	defer bg.Wait()
	defer bgCancel()
	bg.Go(func() { service.Run(bgCtx) })
	updateCtx, endUpdates := context.WithCancel(bgCtx)
	defer endUpdates()
	bg.Go(func() { service.RunUpdates(updateCtx) })
	slog.Info("vecnet-hub: local hub listening", "socket", p.Socket)
	fmt.Fprintf(stdout, "vecnet-hub listening on %s\n", p.Socket)

	return serving{
		hub: h, srv: srv, failed: failed, drain: drain, retry: httpapi.DefaultRestartRetry, closeStop: closeStop,
		restart: restart, update: update,
		ending: endUpdates, // npm can need all the time that systemd gives
	}.untilStopped(ctx)
}

// newLocalUpdateService is newUpdateService for a hub that nobody watches: it goes back
// from a release that does not work.
func newLocalUpdateService(cfg serveConfig, restart func()) *selfupdate.Service {
	cfg.UpdateInterval = selfupdate.DefaultInterval
	update := newUpdateService(cfg, restart)
	update.Rollback, update.NPMStopGrace = true, localNPMStopGrace
	// Detect runs npm also while updates are off, when nothing may reach the registry.
	update.Sys.Run = selfupdate.WithoutNotifier(update.Sys.Run)
	return update
}

// localSibling is the path of the vecnet that npm installed with this program.
func localSibling() string {
	exe, err := os.Executable()
	if err == nil {
		exe, err = filepath.EvalSymlinks(exe)
	}
	if err != nil {
		slog.Warn("vecnet-hub: cannot find the vecnet beside this program", "err", err)
		return ""
	}
	return filepath.Join(filepath.Dir(exe), "vecnet")
}

// lockLocal takes the lock that a local hub holds as long as it runs. The file
// is never deleted: two hubs could then each lock a file of that name.
func lockLocal(path string) (unlock func(), err error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open the lock file: %w", err)
	}
	ok, err := platform.TryLock(f)
	if err != nil {
		err = fmt.Errorf("lock %s: %w. The home directory must be on a file system with file locks", path, err)
	} else if !ok {
		err = errors.New("the local hub is already running. Check it with: vecnet local status")
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return func() { f.Close() }, nil
}

// databaseError is a database that no hub of this version can start with. Its text ends
// with the way out.
type databaseError struct{ text string }

func (e *databaseError) Error() string { return e.text }

// startAnew is the last way out: any other one keeps the messages.
const startAnew = "To start with a new database, which deletes the messages: vecnet local disable --purge, then vecnet local enable --write"

// damaged returns a databaseError when err says that the database at path is damaged,
// else err. What a newer release wrote can look damaged to the SQLite of this one, so with
// one in newer the text does not begin with the advice to delete the messages.
func damaged(path, version string, newer localhub.NewerHubs, err error) error {
	var code interface{ Code() int }
	if !errors.As(err, &code) || code.Code()&255 != 11 && code.Code()&255 != 26 { // SQLITE_CORRUPT, SQLITE_NOTADB
		return err
	}
	if newer != (localhub.NewerHubs{}) {
		return &databaseError{fmt.Sprintf("vecnet %s cannot read the database %s (%v). A newer vecnet may have changed it, or it is damaged. %s", version, path, err, wayOn(newer))}
	}
	return &databaseError{fmt.Sprintf("the database %s is damaged (%v). %s", path, err, startAnew)}
}

// wayOn says what a person can do with a database that is too new.
func wayOn(newer localhub.NewerHubs) string {
	const again, then = "Install the newer one again: npm install -g vecnet", ", then vecnet local enable --write"
	switch {
	case newer.Ran != "":
		return again + "@" + newer.Ran + then
	case newer.Failed != "":
		return fmt.Sprintf("vecnet %s failed here. When a release that is newer than %s is out, install that%s. %s", newer.Failed, newer.Failed, then, startAnew)
	}
	return again + then
}

// openLocalHub opens the database, which must not be a main hub's or a newer
// release's, and makes sure that the credential file works.
func openLocalHub(ctx context.Context, p localapi.Paths, newer localhub.NewerHubs) (h *hub.Hub, machine string, err error) {
	// Check mode and unknown migrations read-only before opening the store or
	// running migrations: opening the store writes to hub.db and can fail on what
	// a newer release changed.
	version := buildinfo.Current().Version
	if err := refuseNewer(ctx, p.DB, version, newer); err != nil {
		return nil, "", err
	}
	// SQLite would create it with the umask's mode, and gives its other files the
	// mode of this one.
	f, err := os.OpenFile(p.DB, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, "", fmt.Errorf("open the database: %w", err)
	}
	if err := errors.Join(f.Chmod(0o600), f.Close()); err != nil {
		return nil, "", fmt.Errorf("make the database private: %w", err)
	}
	db, err := openStoreWith(p.Dir, "normal")
	if err != nil {
		return nil, "", err
	}
	defer func() {
		if err != nil {
			db.Close()
		}
	}()
	if err := hub.CheckMode(ctx, db, true); err != nil {
		return nil, "", err
	}
	if err := db.SetMeta(ctx, metaLocalVersion, version); err != nil {
		return nil, "", err
	}
	if h, err = hub.New(db, hub.LocalConfig(p.Dir), nil); err != nil {
		return nil, "", err
	}
	if machine, err = h.EnsureMachine(ctx); err != nil {
		return nil, "", err
	}
	if err := ensureCredential(ctx, h, machine, p.Credential); err != nil {
		return nil, "", err
	}
	return h, machine, nil
}

// refuseNewer refuses a database that belongs to a main hub or has a migration
// which this build lacks. hub.db and any existing -wal keep their bytes; SQLite
// may create side files (an empty -wal and -shm) while reading a WAL database.
func refuseNewer(ctx context.Context, path, version string, newer localhub.NewerHubs) error {
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return fmt.Errorf("open the database: %w", err)
	}
	db, err := store.OpenReadOnly(path)
	if err != nil {
		return err
	}
	defer db.Close()
	if err := hub.CheckModeReadOnly(ctx, db, true); err != nil {
		return err
	}
	unknown, err := store.UnknownMigrations(ctx, db.DB)
	if err != nil || len(unknown) == 0 {
		return err
	}
	if newer == (localhub.NewerHubs{}) { // update.json was lost
		if last, err := db.Meta(ctx, metaLocalVersion); err == nil && selfupdate.Newer(last, version) {
			newer.Ran = last
		}
	}
	return &databaseError{fmt.Sprintf("the local hub's database was changed by a newer vecnet, and vecnet %s is too old for it. %s", version, wayOn(newer))}
}

// ensureCredential replaces the machine's credential when the file at path is
// missing or has none that works. Messages stay. The file is private afterwards.
func ensureCredential(ctx context.Context, h *hub.Hub, machine, path string) error {
	raw, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("read the credential: %w", err)
	}
	c, err := h.Auth.Resolve(ctx, strings.TrimSpace(string(raw)))
	if err == nil && c.PrincipalID == machine {
		if err := os.Chmod(path, 0o600); err != nil {
			return fmt.Errorf("make the credential private: %w", err)
		}
		return nil
	}
	if err != nil && !errors.Is(err, auth.ErrUnauthenticated) {
		return err
	}
	secret, err := h.ReissueMachine(ctx, machine)
	if err != nil {
		return err
	}
	// A client may be reading the file.
	f, err := platform.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return fmt.Errorf("save the credential: %w", err)
	}
	_, err = f.WriteString(secret + "\n")
	if err = errors.Join(err, f.Close()); err == nil {
		err = platform.Replace(f.Name(), path)
	}
	if err != nil {
		_ = os.Remove(f.Name())
		return fmt.Errorf("save the credential: %w", err)
	}
	return nil
}
