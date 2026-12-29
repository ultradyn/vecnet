//go:build linux

package clientproc

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"golang.org/x/sys/unix"

	"github.com/XertroV/vecnet/internal/localapi"
)

// ErrFormat means the file exists but is not in a known format.
var ErrFormat = errors.New(localapi.TextUnsupportedVersion)

// ClaudeRow is what Claude Code records about one running session.
type ClaudeRow struct {
	SessionID, Cwd, Status, Version, Name, Tmux string
	Updated                                     time.Time // statusUpdatedAt, else updatedAt; zero if absent
}

// ClaudeRow reads id's row, sessions/<pid>.json below the config directory. It
// is fs.ErrNotExist when there is none, or only one that an earlier process with
// the same pid left behind.
//
// Claude Code creates the row under the user's umask, so umask 002 leaves it
// group-writable. That is still private when only the user can enter the
// directory that holds it. The sessions directory may be a symlink, so the
// row is opened through the directory that was checked, never by path again.
func (t Tree) ClaudeRow(configDir string, id ID) (ClaudeRow, error) {
	dir, err := unix.Open(filepath.Join(configDir, "sessions"), unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return ClaudeRow{}, err
	}
	defer unix.Close(dir)
	name := strconv.Itoa(id.PID) + ".json"
	fd, err := unix.Openat(dir, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return ClaudeRow{}, err
	}
	f := os.NewFile(uintptr(fd), name)
	defer f.Close()
	uid := os.Geteuid()
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil || st.Mode&unix.S_IFMT != unix.S_IFREG || int(st.Uid) != uid {
		return ClaudeRow{}, errors.New("claude session row must be a regular file owned by this user")
	}
	if st.Mode&0o022 != 0 {
		var holder unix.Stat_t
		if err := unix.Fstat(dir, &holder); err != nil || int(holder.Uid) != uid || holder.Mode&0o077 != 0 {
			return ClaudeRow{}, errors.New("claude session row is writable by other users; make the config directory's sessions directory owner-only (chmod 700)")
		}
	}
	raw, err := readStart(f)
	if err != nil && !errors.Is(err, errTooLong) {
		return ClaudeRow{}, err
	}
	var row struct {
		SessionID       string          `json:"sessionId"`
		ProcStart       string          `json:"procStart"`
		Cwd             string          `json:"cwd"`
		Status          string          `json:"status"`
		Version         string          `json:"version"`
		Name            string          `json:"name"`
		Tmux            string          `json:"tmux"`
		StatusUpdatedAt json.RawMessage `json:"statusUpdatedAt"`
		UpdatedAt       json.RawMessage `json:"updatedAt"`
	}
	if err != nil || json.Unmarshal(raw, &row) != nil || !localapi.ValidSessionID(row.SessionID) {
		return ClaudeRow{}, ErrFormat
	}
	if _, err := strconv.ParseUint(row.ProcStart, 10, 64); err != nil { // not a start time
		return ClaudeRow{}, ErrFormat
	}
	if row.ProcStart != id.Start {
		return ClaudeRow{}, fs.ErrNotExist
	}
	updated := parseUnixMilli(row.StatusUpdatedAt)
	if updated.IsZero() {
		updated = parseUnixMilli(row.UpdatedAt)
	}
	return ClaudeRow{
		SessionID: row.SessionID, Cwd: row.Cwd, Status: row.Status,
		Version: row.Version, Name: row.Name, Tmux: row.Tmux,
		Updated: updated,
	}, nil
}

func parseUnixMilli(raw json.RawMessage) time.Time {
	if len(raw) == 0 {
		return time.Time{}
	}
	var ms int64
	if json.Unmarshal(raw, &ms) != nil || ms <= 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms).UTC()
}

// ClaudeState translates the status of a row.
func ClaudeState(status string) localapi.State {
	switch status {
	case "busy":
		return localapi.StateWorking
	case "idle", "shell":
		return localapi.StateIdle
	case "waiting":
		return localapi.StateWaiting
	}
	return localapi.StateUnknown
}
