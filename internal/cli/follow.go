package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"syscall"
	"time"

	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/hubid"
)

func movedNotice(err error) (envelope.HubNotice, bool) {
	var he *hubError
	if !errors.As(err, &he) || he.Status != http.StatusGone || he.Code != "hub_moved" {
		return envelope.HubNotice{}, false
	}
	raw, e := json.Marshal(he.Details["notice"])
	if e != nil {
		return envelope.HubNotice{}, false
	}
	var n envelope.HubNotice
	if json.Unmarshal(raw, &n) != nil || n.Kind != "moving" || n.NoticeID == "" {
		return envelope.HubNotice{}, false
	}
	return n, true
}

// errMoveUnsaved marks a follow that no check refused: a local file could not
// be read or written, or changed meanwhile, so the same follow can succeed later.
var errMoveUnsaved = errors.New("hub move not saved")

// moveUnsaved keeps cause, so that a watch can tell missing rights from a busy file.
func moveUnsaved(reason string, cause error) error {
	return &relocationError{Code: "relocation_unverified", Reason: reason, Err: fmt.Errorf("%w: %w", errMoveUnsaved, cause)}
}

// errMoveOvertaken marks a refusal that another process causes by following the
// same move first.
var errMoveOvertaken = errors.New("hub move already made")

var (
	errPinsChanged     = errors.New("pins changed while verifying")
	errProfilesChanged = errors.New("profiles changed while verifying")
)

// localFileError tells a file that could not be locked, read or written from a
// refusal of what is in it.
func localFileError(err error) bool {
	var errno syscall.Errno
	return errors.Is(err, errStateBusy) || errors.As(err, &errno)
}

func (a *app) follow(ctx context.Context, name string, p Profile, n envelope.HubNotice) (string, error) {
	refuse := func(reason string) (string, error) {
		return "", &relocationError{Code: "relocation_unverified", Reason: reason}
	}
	overtaken := func(reason string) error {
		return &relocationError{Code: "relocation_unverified", Reason: reason, Err: errMoveOvertaken}
	}
	failed := func(err error, reason string) (string, error) {
		switch {
		case errors.Is(err, errPinsChanged), errors.Is(err, errProfilesChanged):
		case errors.Is(err, errConfigEdited):
			reason = errConfigEdited.Error()
		case localFileError(err):
			reason = "the move was not saved: " + err.Error()
		default:
			return refuse(reason)
		}
		return "", moveUnsaved(reason, err)
	}
	allow := p.AllowInsecureHTTP || a.getenv(insecureEnv) == "1"
	// Refuse a secret-bearing URL before any request, and before printing it.
	if checkHubURL(p.Hub, allow) != nil {
		return refuse("invalid source hub")
	}
	if checkHubURL(n.Hub, allow) != nil || n.Kind != "moving" {
		return refuse("notice does not describe this hub moving")
	}
	if checkHubURL(n.NewURL, allow) != nil {
		return refuse("invalid or unchanged destination")
	}
	old, err := hubid.NormalizeURL(p.Hub)
	if err != nil {
		return refuse("invalid source hub")
	}
	source, err := hubid.NormalizeURL(n.Hub)
	if err != nil || source != old || n.Kind != "moving" {
		return refuse("notice does not describe this hub moving")
	}
	next, err := hubid.NormalizeURL(n.NewURL)
	if err != nil || next == old {
		return refuse("invalid or unchanged destination")
	}
	pp, err := pinsPath(a.getenv)
	if err != nil {
		return refuse("cannot locate pins")
	}
	// One copy serves every check, and the save compares it with the file: a pin
	// that could not be read, or came later, must not count as absent.
	records, err := readPins(pp)
	if err != nil {
		return failed(err, "cannot read pins")
	}
	pin, _ := pinFrom(records, name, p)
	snapshotPin := pin
	if pin == "" {
		doc, _, e := verifyHub(ctx, old, "", allow)
		if e != nil {
			return refuse("cannot pin the old hub")
		}
		pin = doc.Pubkey
	}
	if hubid.VerifyNotice(pin, n) != nil {
		return refuse("invalid moving notice signature")
	}
	issued, err := envelope.ParseTime(n.IssuedAt)
	if err != nil {
		return refuse("invalid notice issue time")
	}
	expires, err := envelope.ParseTime(n.ExpiresAt)
	if err != nil || !expires.After(time.Now()) || n.ClearedAt != "" {
		return refuse("moving notice is no longer active")
	}
	replay := func(r pinRecord) bool {
		if r.LastMove == nil {
			return false
		}
		last, e := envelope.ParseTime(r.LastMove.IssuedAt)
		return e != nil || !issued.After(last)
	}
	if replay(records[name]) {
		return "", overtaken("moving notice was already followed")
	}
	_, _, err = verifyHub(ctx, next, pin, allow)
	if err != nil {
		return "", err
	}
	path, err := configPath(a.getenv)
	if err != nil {
		return refuse("cannot locate config")
	}
	cfg, err := loadConfig(path)
	if err != nil {
		return failed(err, "cannot read config")
	}
	edits := map[string]map[string]string{}
	snapshots := map[string]Profile{}
	for profile, candidate := range cfg.Profiles {
		hub, e := hubid.NormalizeURL(candidate.Hub)
		candidatePin, _ := pinFrom(records, profile, candidate)
		if e == nil && hub == old && (candidatePin == pin || profile == name && candidatePin == snapshotPin) {
			edits[profile] = map[string]string{"hub": next, "hub_pubkey": pin}
			snapshots[profile] = candidate
		}
	}
	// An earlier follow, here or in another process, may have saved the config
	// and then failed on the pins. Only the record is left to write.
	half := p
	half.Hub, half.HubPubkey = next, pin
	if cfg.Profiles[name] == half {
		edits[name], snapshots[name] = nil, p
	}
	if current, ok := snapshots[name]; !ok || current != p {
		return "", overtaken("profile changed while verifying; retry the command")
	}
	err = a.updatePins(func(current map[string]pinRecord) error {
		if replay(current[name]) {
			return overtaken("moving notice was already followed")
		}
		if !reflect.DeepEqual(records, current) {
			return errPinsChanged
		}
		// Find out that the pins can be written before the config names the new
		// hub: other watches need the record to accept the change.
		if err := writePins(pp, current); err != nil {
			return err
		}
		if err := editProfilesIf(path, edits, func(latest Config) error {
			if !reflect.DeepEqual(cfg, latest) {
				return errProfilesChanged
			}
			return nil
		}); err != nil {
			return err
		}
		for profile := range edits {
			r := current[profile]
			// Every rewritten profile records the move, whatever pinned the
			// old hub (§21.5 The pin).
			r.Hub, r.Pubkey, r.How = next, pin, "follow"
			r.TofuTriedAt = ""
			if r.PinnedAt == "" {
				r.PinnedAt = time.Now().UTC().Format(time.RFC3339Nano)
			}
			r.LastMove = &moveRecord{From: old, To: next, NoticeID: n.NoticeID, IssuedAt: n.IssuedAt}
			current[profile] = r
		}
		return nil
	})
	if errors.Is(err, errMoveOvertaken) {
		return "", err
	}
	if err != nil {
		return failed(err, err.Error())
	}
	fp, _ := hubid.Fingerprint(pin)
	where := "the hub"
	if shown, ok := printableHub(next, allow); ok {
		where = shown
	}
	fmt.Fprintf(a.stderr, "%s\n", unbidi(flatten(fmt.Sprintf("profile %s now uses %s (key %s verified)", name, where, fp))))
	return next, nil
}

// halfFollowed reports that p already names the hub that the known moving
// notice announces, with the key this watch proved, but no move is recorded: a
// follow saved the config and not the pins. Following again repeats every check
// and writes the record.
func (w *watcher) halfFollowed(p Profile) bool {
	if w.move == nil || w.pin == "" || p.HubPubkey != w.pin || w.a.getenv("VECNET_NO_FOLLOW") == "1" {
		return false
	}
	hub, e1 := hubid.NormalizeURL(p.Hub)
	next, e2 := hubid.NormalizeURL(w.move.NewURL)
	return e1 == nil && e2 == nil && hub == next
}

func (a *app) followFailure(err error) (bool, error) {
	var he *hubError
	if !errors.As(err, &he) || he.Status != http.StatusGone || he.Code != "hub_moved" {
		return false, err
	}
	_, name, p, e := a.profileSelection()
	if e != nil {
		return true, e
	}
	if a.getenv("VECNET_NO_FOLLOW") == "1" {
		return true, &relocationError{Code: "relocation_unverified", Reason: fmt.Sprintf("hub moved; run `vecnet --net %s profile follow`", peerName(name))}
	}
	n, ok := movedNotice(err)
	if !ok {
		return true, &relocationError{Code: "relocation_unverified", Reason: "hub returned an invalid moving notice"}
	}
	_, e = a.follow(a.ctx, name, p, n)
	return true, e
}
