package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"slices"
	"sync"
	"time"
)

// localDigestName holds the digests that localStartup may use instead of reading
// the executable again. Whatever is wrong with it, the executable is read.
const localDigestName = "executable-digests.json"

// localDigestLimit is enough for the copies that take turns on one machine.
const localDigestLimit = 8

// localDigestEntry is the digest of one executable, with the state of the file
// that it was read from. A replacement has another file number or change time,
// also where version, size and modification time are the same.
type localDigestEntry struct {
	Path     string `json:"path"`
	Size     int64  `json:"size"`
	Modified int64  `json:"modified_ns"`
	Changed  int64  `json:"changed_ns"`
	File     uint64 `json:"file"` // inode, or the file ID on Windows
	SHA256   string `json:"sha256"`
}

// Seams of the digest tests. Tests point localExecutable at files that do not
// exist, so it cannot serve here.
var (
	localDigestExecutable = os.Executable
	localDigestCopy       = io.Copy
)

type localDigestState struct {
	known bool              // this process read the file
	sum   string            // its digest, or empty if it could not be read
	entry *localDigestEntry // for the cache, or nil
	cache *localDigestCache // set while localStartup runs
}

var localDigest struct {
	sync.Mutex
	localDigestState
}

// localDigestCache is the use that one localStartup makes of the saved digests.
type localDigestCache struct {
	app *app
	sum string
}

// localBinarySHA256 is the digest of the file at the path of this executable, or
// empty if that cannot be read. An update can have replaced the file since this
// process started. It is read once per process, when the digest is first needed.
func localBinarySHA256() string {
	sum, _ := localExecutableDigest()
	return sum
}

// localExecutableDigest also reports whether the digest is of bytes that this
// process read, not a saved one.
func localExecutableDigest() (string, bool) {
	localDigest.Lock()
	defer localDigest.Unlock()
	if localDigest.known {
		return localDigest.sum, true
	}
	path, err := localDigestExecutable()
	if c := localDigest.cache; c != nil && err == nil {
		if c.sum == "" {
			c.sum = c.app.savedLocalDigest(path)
		}
		if c.sum != "" {
			return c.sum, false
		}
	}
	localDigest.known = true
	if err == nil {
		localDigest.sum, localDigest.entry = hashLocalExecutable(path)
	}
	return localDigest.sum, true
}

// localOtherBinary reports that digest is of another executable than this one.
// An unknown digest on either side does not say so.
func localOtherBinary(digest string) bool {
	if digest == "" {
		return false
	}
	own := localBinarySHA256()
	return own != "" && own != digest
}

// useLocalDigestCache lets the digest come from the cache until the returned
// function is called. Whatever runs later, such as an enrollment, reads the file.
func (a *app) useLocalDigestCache() (done func()) {
	localDigest.Lock()
	defer localDigest.Unlock()
	known := localDigest.known
	localDigest.cache = &localDigestCache{app: a}
	return func() {
		localDigest.Lock()
		localDigest.cache = nil
		read := localDigest.known && !known
		localDigest.Unlock()
		if read {
			a.saveLocalDigest()
		}
	}
}

// hashLocalExecutable returns the digest of the file at path, and an entry for
// the cache unless the file may be changing.
func hashLocalExecutable(path string) (string, *localDigestEntry) {
	f, err := os.Open(path)
	if err != nil {
		return "", nil
	}
	defer f.Close()
	// Content and identity come from one handle: path can lead to another file
	// at any time.
	before, ok := localDigestIdentity(f)
	h := sha256.New()
	if _, err := localDigestCopy(h, f); err != nil {
		return "", nil
	}
	sum := hex.EncodeToString(h.Sum(nil))
	entry, still := localDigestIdentity(f)
	// Some file systems keep times to two seconds, so a file that changed just
	// now can change again without a trace.
	if !ok || !still || entry != before || !localRegistryPath(path) || time.Since(time.Unix(0, entry.Changed)).Abs() < 2*time.Second {
		return sum, nil
	}
	entry.Path, entry.SHA256 = path, sum
	return sum, &entry
}

func (a *app) localDigests() []localDigestEntry {
	raw, err := a.readLocalState(localDigestName)
	if err != nil {
		return nil
	}
	var entries []localDigestEntry
	if json.Unmarshal(raw, &entries) != nil {
		return nil
	}
	return slices.DeleteFunc(entries, func(e localDigestEntry) bool { return !localRegistryHash(e.SHA256) })
}

// savedLocalDigest returns the saved digest of the file at path, or nothing if
// that file is not the one it was read from.
func (a *app) savedLocalDigest(path string) string {
	entries := a.localDigests()
	i := slices.IndexFunc(entries, func(e localDigestEntry) bool { return e.Path == path })
	if i < 0 {
		return ""
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	now, ok := localDigestIdentity(f)
	now.Path, now.SHA256 = path, entries[i].SHA256
	if !ok || now != entries[i] {
		return ""
	}
	return now.SHA256
}

// saveLocalDigest saves the digest that this process read, if it is news. It is
// best effort: without it the next command reads the executable again.
func (a *app) saveLocalDigest() {
	localDigest.Lock()
	entry := localDigest.entry
	localDigest.Unlock()
	if entry == nil {
		return
	}
	ctx, cancel := context.WithTimeout(a.localRegistryContext(), localScheduleBudget())
	defer cancel()
	unlock, err := a.lockLocalState(ctx, "executable-digests")
	if err != nil {
		return
	}
	defer unlock()
	entries := a.localDigests()
	if slices.Contains(entries, *entry) {
		return
	}
	entries = slices.DeleteFunc(entries, func(e localDigestEntry) bool { return e.Path == entry.Path })
	entries = append(entries, *entry)
	entries = entries[max(0, len(entries)-localDigestLimit):]
	_ = a.writeLocalState(localDigestName, mustLocalJSON(entries))
}
