package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"

	"github.com/XertroV/vecnet/internal/platform"
)

// errDisplayDeferred means neither output nor acknowledgement is authorized.
// Ownership and positive proof must be checked again under the shared lock.
var errDisplayDeferred = errors.New("monitor display deferred")

// Causes of a deferral, besides a busy lock or a failed read or write. The
// watch names them on stderr (heldBack).
var (
	errStateUnverified = errors.New("the hub has not confirmed the caller")
	errStateOtherPeer  = errors.New("the state belongs to another peer")
	errStateOtherHub   = errors.New("the state was saved for another hub or credential")
	errStateUnnamed    = errors.New("the state does not name its hub and peer")
	errStateDamaged    = errors.New("the state is damaged")
	errStateClaimed    = errors.New("the delivery is claimed")
)

var hookCredentialPattern = regexp.MustCompile(`^[a-f0-9]{16}$`)

// The operator's subject is outside hookID's peer/principal grammar.
const monitorOperatorCaller = "role:operator"

// confirmed reports whether the hub has named the caller.
func (id *hookIdentity) confirmed() bool { return id != nil && id.Hub != "" && id.Caller != "" }

// displayState runs inside update's lock. update deliberately recovers broken
// state for ordinary hooks; a monitor must instead preserve that uncertainty.
func (f stateFile) displayState(s *hookState, id *hookIdentity, fresh bool) error {
	if !id.confirmed() {
		return errStateUnverified
	}
	raw, err := platform.ReadFile(f.path)
	if errors.Is(err, os.ErrNotExist) && fresh {
		s.bind(*id)
		return nil
	}
	var stored *hookState
	if err != nil {
		return err
	}
	if json.Unmarshal(raw, &stored) != nil || stored == nil {
		return errStateDamaged
	}
	if err := s.displayScope(*id); err != nil {
		return err
	}
	s.bind(*id) // only a state without evidence may bootstrap without complete identity
	return nil
}

// displayScope reports why s is not id's own display record, if it is not.
func (s *hookState) displayScope(id hookIdentity) error {
	hasEvidence := len(s.Shown) != 0 || len(s.Displayed) != 0 || len(s.Claims) != 0 || len(s.Replay) != 0 || s.AppCursor != "" || s.PollCursor != ""
	if hasEvidence && (s.Hub == "" || s.Caller == "") {
		return errStateUnnamed
	}
	hasScope := s.Hub != "" || s.Caller != "" || s.As != "" || s.Cred != ""
	switch {
	case (s.Caller != "" && s.Caller != id.Caller) || (hasScope && s.As != id.As):
		return errStateOtherPeer
	case s.Cred != "" && s.Cred != id.Cred && !hookCredentialPattern.MatchString(s.Cred):
		return errStateDamaged
	case s.Caller != "" && (s.Hub != id.Hub || (s.Cred != "" && s.Cred != id.Cred)):
		return errStateOtherHub
	}
	return nil
}

// prepareDisplay can finish the initial bootstrap after a busy lock. Only
// initial absence permits creation; loss of already established state defers.
func (f stateFile) prepareDisplay(ctx context.Context, id *hookIdentity, fresh bool) error {
	return f.updateMode(ctx, func(s *hookState) error {
		err := f.displayState(s, id, fresh)
		if errors.Is(err, errStateOtherHub) {
			// The same authenticated caller after a hub move, a repoint or a
			// credential rotation: its proof, claims and cursors stay valid.
			if id.Caller == monitorOperatorCaller && s.Hub != id.Hub && s.Cred != id.Cred {
				// Every hub has an operator, so this may be another hub's log.
				s.PollCursor, s.AppCursor, s.BacklogClear = "", "", false
			}
			s.Hub, s.Cred = id.Hub, id.Cred
			return nil
		}
		return err
	}, true, fresh)
}

// displayFor serializes the proof/ownership check, complete stdout write and
// publication with all hook/receipt/release writers. Reservations never prove
// display and an unresolved claim cannot authorize a competing print. replace
// puts the new state in place once the line is out.
func (f stateFile) displayFor(ctx context.Context, id *hookIdentity, deliveryID string, replay bool, display func() error, replace func(old, new string) error) error {
	if !id.confirmed() { // the reason to give also when there is no state yet
		return fmt.Errorf("%w: %w", errDisplayDeferred, errStateUnverified)
	}
	attempted := false
	var outputErr error
	err := f.updateBy(ctx, func(s *hookState) error {
		if err := f.displayState(s, id, false); err != nil {
			return err
		}
		if slices.ContainsFunc(s.Claims, func(r claimRef) bool { return r.ID == deliveryID }) {
			return errStateClaimed
		}
		if !replay && slices.Contains(s.Displayed, deliveryID) {
			return nil
		}
		attempted = true
		outputErr = display()
		if outputErr != nil {
			return outputErr
		}
		s.recordDisplay(deliveryID)
		s.Replay = slices.DeleteFunc(s.Replay, func(r replayRef) bool { return r.ID == deliveryID })
		return nil
	}, true, false, func(path string, raw []byte) error { return writeCodexDurableBy(path, raw, replace) })
	if outputErr != nil {
		return outputErr
	}
	if err != nil {
		if attempted {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return err // the watch was stopped while it waited to record the line
			}
			// Stdout cannot be rolled back. Stop before ack or a retry that
			// could print again after an unsuccessful proof publication.
			next := "start the watch again"
			if unwritable(err) {
				next = fmt.Sprintf("fix the access to %s and %s", deniedPath(err, filepath.Dir(f.path)), next)
			}
			return fmt.Errorf("%w: display state commit failed: %v; %s", errWatchOutput, err, next)
		}
		return fmt.Errorf("%w: %w", errDisplayDeferred, err)
	}
	return nil
}

// unwritable reports a failure that waiting does not end. The answer of a
// read-only file system is not an fs.ErrPermission.
func unwritable(err error) bool {
	return errors.Is(err, fs.ErrPermission) || errors.Is(err, errReadOnlyFS)
}

// deniedPath is the path to fix after an unwritable err, or dir when err names
// none. A path that is missing or out of reach stands for the directory above.
func deniedPath(err error, dir string) string {
	var at *fs.PathError
	if !errors.As(err, &at) {
		return dir
	}
	path := at.Path
	for {
		_, err := os.Lstat(path)
		if parent := filepath.Dir(path); err != nil && parent != path {
			path = parent
			continue
		}
		return path
	}
}

// probe creates and removes a file beside the state. In a read-only directory
// the lock can still open, so displayFor would fail only after its output.
func (f stateFile) probe() error {
	dir := filepath.Dir(f.path)
	if err := platform.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := platform.CreateTemp(dir, "."+filepath.Base(f.path)+".*")
	if err != nil {
		return err
	}
	tmp.Close()
	_ = os.Remove(tmp.Name()) // a virus scanner can hold a new file open on Windows
	return nil
}

// displayUnrecorded is displayFor for a state that cannot be written. It
// records nothing, so another consumer may show the delivery again. What the
// state says about the delivery still counts when it can be read.
func (f stateFile) displayUnrecorded(ctx context.Context, id *hookIdentity, deliveryID string, replay bool, display func() error) error {
	hold := func(cause error) error { return fmt.Errorf("%w: %w", errDisplayDeferred, cause) }
	if !id.confirmed() {
		return hold(errStateUnverified)
	}
	unavailable := func(err error) bool { return unwritable(err) || errors.Is(err, os.ErrNotExist) }
	unlock, err := lockPath(ctx, f.path+".lock")
	if err == nil {
		defer unlock()
	} else if !unavailable(err) {
		return hold(err)
	}
	var s hookState
	raw, err := platform.ReadFile(f.path)
	if err == nil && (validateCodexStateJSON(raw) != nil || json.Unmarshal(raw, &s) != nil) {
		return hold(errStateDamaged)
	} else if err != nil && !unavailable(err) {
		return hold(err)
	}
	switch err := s.displayScope(*id); {
	case err == nil, errors.Is(err, errStateOtherHub):
		if slices.ContainsFunc(s.Claims, func(r claimRef) bool { return r.ID == deliveryID }) {
			return hold(errStateClaimed)
		}
		if !replay && slices.Contains(s.Displayed, deliveryID) {
			return nil
		}
	case errors.Is(err, errStateOtherPeer): // says nothing about id, and nothing here changes it
	default:
		return hold(err)
	}
	return display()
}
