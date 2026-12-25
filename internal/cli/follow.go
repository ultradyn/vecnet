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
	errPinsChanged    = errors.New("pins changed while verifying")
	errProfileChanged = errors.New("profile changed while verifying")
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
		case errors.Is(err, errPinsChanged), errors.Is(err, errProfileChanged):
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
		// Only this profile must be as it was verified. Another one that was enrolled,
		// edited or pinned meanwhile is left alone: it follows when it is used.
		for profile := range edits {
			if reflect.DeepEqual(records[profile], current[profile]) {
				continue
			}
			if profile == name {
				return errPinsChanged
			}
			delete(edits, profile)
		}
		// Find out that the pins can be written before the config names the new
		// hub: other watches need the record to accept the change.
		if err := writePins(pp, current); err != nil {
			return err
		}
		if err := editProfilesIf(path, edits, func(latest Config) error {
			for profile := range edits {
				if latest.Profiles[profile] == cfg.Profiles[profile] {
					continue
				}
				if profile == name {
					return errProfileChanged
				}
				delete(edits, profile)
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
	if a.credentialChanged(name, p) {
		return true, errCredentialChanged
	}
	if _, e = a.follow(a.ctx, name, p, n); e != nil {
		// Of several commands that meet a move together only one can make it.
		pause := func(d time.Duration) bool { return sleepCtx(a.ctx, d) }
		if _, moved, _ := a.movedByOther(name, a.sent.Secret, a.sent.Hub, a.sent.pin, &n, pause); moved {
			return true, nil
		}
	}
	return true, e
}

var errCredentialChanged = &relocationError{Code: "relocation_unverified", Reason: "the profile's credential changed while the command ran; retry the command"}

// credentialChanged reports that p is not the credential the command has used.
func (a *app) credentialChanged(name string, p Profile) bool {
	return name != a.sent.name || p.Secret != a.sent.Secret
}

// sentProfile is a profile as a command first used it, with its name and the hub
// key that was known then, from the config or from pins.json.
type sentProfile struct {
	Profile
	name, pin string
}

// sendAs records p, before the first request with its credential, for the rules of
// a hub move. It refuses p when the command runs again and p is another peer now.
func (a *app) sendAs(name string, p Profile) error {
	if a.rerun && a.credentialChanged(name, p) {
		return errCredentialChanged
	}
	if a.sent.name == "" && !a.inHook { // a hook never follows, and has little time
		pin, _ := a.effectivePin(name, p)
		a.sent = sentProfile{Profile: p, name: name, pin: pin}
	}
	return nil
}

// movedByOther reports that another vecnet process made a move of the profile
// name away from the hub base, and returns the profile as it is now: it names the
// recorded destination, holds the recorded pin (which is pin, unless that is "")
// and still has secret. With n, it is the move that n announces, and that pin
// signed n. An error means that the files could not be read.
func (a *app) movedByOther(name, secret, base, pin string, n *envelope.HubNotice, pause func(time.Duration) bool) (Profile, bool, error) {
	from, err := hubid.NormalizeURL(base)
	if err != nil {
		return Profile{}, false, nil
	}
	for again := true; ; again = false {
		current, p, r, locked, err := a.readFollowed()
		if err != nil {
			return Profile{}, false, fmt.Errorf("cannot check whether the profile followed a move: %w", err)
		}
		hub, err := hubid.NormalizeURL(p.Hub)
		if err != nil || hub == from || current != name || p.Secret != secret {
			return Profile{}, false, nil
		}
		if m := r.LastMove; m != nil && m.From == from && m.To == hub && r.Hub == hub &&
			r.Pubkey != "" && (p.HubPubkey == "" || p.HubPubkey == r.Pubkey) && (pin == "" || pin == r.Pubkey) {
			return p, n == nil || announcedMove(*n, *m, r.Pubkey), nil
		}
		// Without the lock this may be the moment between the two saves of a follow.
		if locked || !again || !pause(watchMinBackoff) {
			return Profile{}, false, nil
		}
	}
}

// announcedMove reports that m records the move that n announces, and that pin
// signed n.
func announcedMove(n envelope.HubNotice, m moveRecord, pin string) bool {
	from, e1 := hubid.NormalizeURL(n.Hub)
	to, e2 := hubid.NormalizeURL(n.NewURL)
	return e1 == nil && e2 == nil && from == m.From && to == m.To && n.NoticeID == m.NoticeID && hubid.VerifyNotice(pin, n) == nil
}

// readFollowed reads the profile and its pin record under the pins lock, which
// follow holds while it writes both. A process that may not take the lock reads
// them without it.
func (a *app) readFollowed() (name string, p Profile, r pinRecord, locked bool, err error) {
	var profErr error
	err = a.updatePins(func(records map[string]pinRecord) error {
		_, name, p, profErr = a.profileSelection()
		r = records[name]
		return errPinsReadOnly
	})
	if errors.Is(err, errPinsReadOnly) {
		return name, p, r, true, profErr
	}
	if heldByOther(err) {
		return name, p, r, false, err
	}
	if _, name, p, err = a.profileSelection(); err != nil {
		return name, p, r, false, err
	}
	records, err := a.savedPins()
	return name, p, records[name], false, err
}
