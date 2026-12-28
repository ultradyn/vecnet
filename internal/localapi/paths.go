package localapi

import (
	"encoding/json"
	"fmt"
	"os"
	"path"
)

// maxSocketPath is what fits in Linux's 108-byte sun_path with its final NUL.
const maxSocketPath = 107

// Paths are the files of the local hub of one user.
type Paths struct {
	Home, Dir, DB, Socket, Lock, Credential, Install, InstallLock, Update, Host, Waiters, Config, Unit string
}

// PathsFor returns the paths below home, which must be absolute. XDG_* and
// VECNET_CONFIG do not count: sessions that set them differently must still
// reach the same hub.
func PathsFor(home string) (Paths, error) {
	if !path.IsAbs(home) {
		return Paths{}, fmt.Errorf("the home directory %q is not an absolute path. Set HOME to one", home)
	}
	home = path.Clean(home)
	share := path.Join(home, ".local/share/vecnet")
	dir := path.Join(share, "local")
	p := Paths{
		Home:        home,
		Dir:         dir,
		DB:          path.Join(dir, "hub.db"),
		Socket:      path.Join(dir, "hub.sock"),
		Lock:        path.Join(dir, "hub.lock"),
		Credential:  path.Join(dir, "credential"),
		Install:     path.Join(dir, "install.json"),
		InstallLock: path.Join(share, "local.lock"), // outside dir, which --purge deletes
		Update:      path.Join(dir, "update.json"),
		Host:        path.Join(dir, "host.json"),
		Waiters:     path.Join(dir, "waiters"),
		Config:      path.Join(home, ".config/vecnet/local.toml"),
		Unit:        path.Join(home, ".config/systemd/user/vecnet-local.service"),
	}
	if n := len(p.Socket); n > maxSocketPath {
		return Paths{}, fmt.Errorf("the socket path %s has %d bytes, and Linux allows %d. Use a shorter home directory", p.Socket, n, maxSocketPath)
	}
	return p, nil
}

// UpdateFile is update.json, what the hub remembers of its releases and its starts.
type UpdateFile struct {
	LastVersion     string `json:"last_version"`     // of the hub that ran last
	RepairedVersion string `json:"repaired_version"` // the last one whose commands after the update worked
	FailedVersion   string `json:"failed_version"`
	FailedAt        string `json:"failed_at"`
	FailedReason    string `json:"failed_reason"`
	// StartingVersion is a release whose hub was started and does not listen yet. An older
	// hub that finds it knows that this release did not start.
	StartingVersion string `json:"starting_version"`
	// StartError is why the hub of StartErrorVersion did not start, with the way out, when
	// that release is not to blame.
	StartError        string `json:"start_error"`
	StartErrorVersion string `json:"start_error_version"`
}

// ReadUpdate reads update.json.
func (p Paths) ReadUpdate() (f UpdateFile, err error) {
	raw, err := os.ReadFile(p.Update)
	if err == nil {
		err = json.Unmarshal(raw, &f)
	}
	if err != nil {
		return UpdateFile{}, err
	}
	return f, nil
}
