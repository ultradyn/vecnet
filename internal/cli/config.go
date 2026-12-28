package cli

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/XertroV/vecnet/internal/platform"
	"github.com/XertroV/vecnet/internal/tui"
)

// Profile is one [profiles.<name>] table of the config file: a hub origin
// and the long-lived credential (peer, principal or operator) used there.
type Profile struct {
	// Enrollment metadata commits one exact local setup intent with its credential.
	// The credential digest stays in the private config, never in inventory.
	EnrollmentIntent     string `toml:"enrollment_intent,omitempty"`
	EnrollmentCredential string `toml:"enrollment_credential,omitempty"`
	EnrollmentHub        string `toml:"enrollment_hub,omitempty"`
	EnrollmentCaller     string `toml:"enrollment_caller,omitempty"`
	Hub                  string `toml:"hub"`
	HubPubkey            string `toml:"hub_pubkey,omitempty"`
	Secret               string `toml:"secret"`
	PeerID               string `toml:"peer_id,omitempty"`
	// AllowInsecureHTTP lets Hub be a plain http:// URL on a host that is
	// not loopback or LAN (checkHubURL); set by enrol --allow-insecure-http.
	AllowInsecureHTTP bool `toml:"allow_insecure_http,omitempty"`
}

// Config is the TOML config file:
//
//	operator_profile = "op"
//	[profiles.op]
//	hub = "https://…"
//	secret = "vn_operator_…"
//	[profiles.home]
//	hub = "https://…"
//	secret = "vn_peer_…"
//
// A profile is selected by --net (hook: --profile), else $VECNET_PROFILE.
// A run naming neither is bare (operator.go): refused for an agent, and for
// a human at a terminal it uses operator_profile, which must hold an
// operator credential. Default is the legacy `default` key: still parsed
// so old files load, never written, and it selects nothing.
type Config struct {
	Default         string             `toml:"default,omitempty"`
	OperatorProfile string             `toml:"operator_profile,omitempty"`
	Profiles        map[string]Profile `toml:"profiles"`
}

// configPath resolves the config file: $VECNET_CONFIG, else
// $XDG_CONFIG_HOME/vecnet/config.toml, else $HOME/.config/vecnet/config.toml.
// Everything goes through getenv so tests never touch the real home.
func configPath(getenv func(string) string) (string, error) {
	if p := getenv("VECNET_CONFIG"); p != "" {
		return p, nil
	}
	if d := getenv("XDG_CONFIG_HOME"); d != "" {
		return filepath.Join(d, "vecnet", "config.toml"), nil
	}
	if h := platform.Home(getenv); h != "" {
		return filepath.Join(h, ".config", "vecnet", "config.toml"), nil
	}
	return "", usageErr("cannot locate the config file: set VECNET_CONFIG, XDG_CONFIG_HOME or HOME")
}

// cacheDir resolves $XDG_CACHE_HOME/vecnet, else $HOME/.cache/vecnet.
func cacheDir(getenv func(string) string) (string, error) {
	if d := getenv("XDG_CACHE_HOME"); d != "" {
		return filepath.Join(d, "vecnet"), nil
	}
	if h := platform.Home(getenv); h != "" {
		return filepath.Join(h, ".cache", "vecnet"), nil
	}
	return "", errors.New("cannot locate the cache dir: set XDG_CACHE_HOME or HOME")
}

// loadConfig reads path; a missing file is an empty Config.
func loadConfig(path string) (Config, error) {
	_, c, err := readConfig(path)
	return c, err
}

// readConfig is loadConfig for a caller that also needs the bytes it read.
func readConfig(path string) ([]byte, Config, error) {
	raw, err := platform.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, Config{}, fmt.Errorf("cannot read the config file: %w", err)
	}
	c, err := parseConfig(path, raw)
	return raw, c, err
}

func parseConfig(path string, raw []byte) (Config, error) {
	var c Config
	if _, err := toml.Decode(string(raw), &c); err != nil {
		return Config{}, configParseErr(path, err)
	}
	if c.Profiles == nil {
		c.Profiles = map[string]Profile{}
	}
	return c, nil
}

// saveConfig writes c to path (mode 0600, directory 0700) atomically.
func saveConfig(path string, c Config) error {
	raw, err := encodeConfig(c)
	if err != nil {
		return err
	}
	return writeFileAtomic(path, raw)
}

func encodeConfig(c Config) ([]byte, error) {
	var b bytes.Buffer
	if err := toml.NewEncoder(&b).Encode(c); err != nil {
		return nil, fmt.Errorf("encode config: %w", err)
	}
	return b.Bytes(), nil
}

// profile returns the profile called name, which callers have already
// chosen (--net, $VECNET_PROFILE or operator_profile; see connect).
func (c Config) profile(name string) (string, Profile, error) {
	if name == "" {
		return "", Profile{}, usageErr("no profile named; pass --net <profile>")
	}
	if len(c.Profiles) == 0 {
		return "", Profile{}, usageErr(fmt.Sprintf("no profile %q: no profile is configured; run `vecnet enrol --hub URL --token T --profile NAME`", name))
	}
	p, ok := c.Profiles[name]
	if !ok {
		return "", Profile{}, usageErr(fmt.Sprintf("no profile %q in the config file", name))
	}
	if p.Hub == "" || p.Secret == "" {
		return "", Profile{}, usageErr(fmt.Sprintf("profile %q needs hub and secret", name))
	}
	return name, p, nil
}

// setOperatorProfile rewrites only the root operator_profile value. Comments,
// secrets and every other byte stay as they were. A missing assignment is
// inserted at the top. The named profile has to be in the file read under the
// lock; a missing file, an empty file, or a config that no longer contains
// that profile is left untouched.
//
// The whole reread, check and replace run under the config lock (the same
// path+".lock" editProfiles uses). A symlink is refused, and the file is not
// replaced if its bytes changed under the lock.
func setOperatorProfile(path, name string) error {
	if name == "" {
		return usageErr("operator_profile name is empty")
	}
	quoted, err := profileString(name)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	unlock, err := lockPath(ctx, path+".lock")
	if err != nil {
		return err
	}
	defer unlock()
	return setOperatorProfileLocked(path, name, quoted)
}

// operatorProfiles lists profiles that hold an operator credential, by name.
// The secret never leaves this process. A hub URL that fails the check is
// replaced with a fixed label so the picker never prints it. allowEnv is
// VECNET_ALLOW_INSECURE_HTTP, which does not make a secret-bearing URL printable.
func operatorProfiles(c Config, allowEnv bool) []tui.ProfileChoice {
	names := make([]string, 0, len(c.Profiles))
	for name, p := range c.Profiles {
		if isOperatorSecret(p.Secret) {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	out := make([]tui.ProfileChoice, len(names))
	for i, name := range names {
		p := c.Profiles[name]
		hub := "unusable; edit the config"
		if where, ok := printableHub(p.Hub, p.AllowInsecureHTTP || allowEnv); ok {
			hub = where
		}
		out[i] = tui.ProfileChoice{Name: name, Hub: hub}
	}
	return out
}

// writeFileAtomic writes data to a temp file beside path and renames it
// over path, so a reader never sees a half-written file. Mode 0600.
func writeFileAtomic(path string, data []byte) error {
	return writeFileAtomicIf(path, data, nil)
}

// writeFileAtomicIf is writeFileAtomic with a check for platform.ReplaceIf.
func writeFileAtomicIf(path string, data []byte, check func() error) error {
	dir := filepath.Dir(path)
	if err := platform.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := platform.CreateTemp(dir, "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, werr := f.Write(data)
	cerr := f.Close()
	if werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = os.Chmod(tmp, 0o600)
	}
	if werr == nil {
		werr = platform.ReplaceIf(tmp, path, platform.BusyLimit, check)
	}
	if werr != nil {
		os.Remove(tmp)
	}
	return werr
}

// cache is the CLI's local state under the cache dir: messages.json maps
// message_id → thread_id (filled from inbox, watch and thread output, read
// by reply). peers.json maps peer_id → display name (filled by watch,
// read by inbox). No cursor is cached: the durable cursor is the hub's acked
// cursor, shared by every consumer of a stream (PROTOCOL §2.3).
type cache struct {
	dir string // "" disables the cache
}

// maxCachedMessages bounds messages.json; the oldest ids (ULIDs sort by
// time) are dropped first.
const maxCachedMessages = 10000

// readJSON returns the map in name, empty when the file is missing or damaged.
// An error means that the file may hold entries that could not be read.
func (c cache) readJSON(name string) (map[string]string, error) {
	m := map[string]string{}
	if c.dir == "" {
		return m, nil
	}
	raw, err := platform.ReadFile(filepath.Join(c.dir, name))
	if errors.Is(err, fs.ErrNotExist) {
		return m, nil
	}
	if err != nil {
		return m, err
	}
	if json.Unmarshal(raw, &m) != nil || m == nil {
		return map[string]string{}, nil
	}
	return m, nil
}

func (c cache) writeJSON(name string, m map[string]string) error {
	if c.dir == "" {
		return errors.New("no cache dir")
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(c.dir, name), raw)
}

// peerNames reads the last known directory, sanitizing cached values too.
func (c cache) peerNames() map[string]string {
	names, _ := c.readJSON("peers.json")
	for id, name := range names {
		names[id] = peerName(name)
	}
	return names
}

// threadOf returns the cached thread of messageID.
func (c cache) threadOf(messageID string) (string, bool) {
	m, _ := c.readJSON("messages.json")
	t, ok := m[messageID]
	return t, ok && t != ""
}

// messageCacheWait is how long an update of messages.json waits for its lock. A
// hook waits here inside its state transaction. Tests change it.
var messageCacheWait = 250 * time.Millisecond

// stoppedCacheWait is what remains of that wait when the command is being stopped.
const stoppedCacheWait = 20 * time.Millisecond

var errCacheBusy = errors.New("another vecnet process is updating it; to reply to these messages, pass --thread")

// tryCacheLock is platform.TryLock; tests replace it.
var tryCacheLock = platform.TryLock

// lockMessages is lockPath for messages.json with three differences. It tries at least
// once, also for a stopped command: a watch is often ended when its line is out. It
// asks more often, because the hooks of all profiles can meet here. And where the lock
// call fails, as on a file system without locks, the caller goes on without the lock.
func (c cache) lockMessages(ctx context.Context) (func(), error) {
	f, err := platform.OpenFile(filepath.Join(c.dir, "messages.json.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	end, stopped := time.Now().Add(messageCacheWait), false
	for {
		ok, err := tryCacheLock(f)
		if ok {
			return func() { platform.Unlock(f); f.Close() }, nil
		}
		if err != nil {
			return func() { f.Close() }, nil
		}
		if !stopped && ctx.Err() != nil {
			stopped, end = true, time.Now().Add(min(stoppedCacheWait, time.Until(end)))
		}
		if !time.Now().Before(end) {
			f.Close()
			return nil, cmp.Or(ctx.Err(), errCacheBusy)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// rememberMessages records message_id → thread_id pairs. Every process of the
// user shares the file, so it is read again under the lock and written back whole.
func (c cache) rememberMessages(ctx context.Context, pairs map[string]string) error {
	if len(pairs) == 0 || c.dir == "" {
		return nil
	}
	merge := func() (m map[string]string, changed bool, err error) {
		m, err = c.readJSON("messages.json")
		if err != nil {
			return nil, false, err // writing back would drop every pair that was not read
		}
		for id, thr := range pairs {
			if id != "" && thr != "" && m[id] != thr {
				m[id] = thr
				changed = true
			}
		}
		return m, changed, nil
	}
	if _, changed, err := merge(); err != nil || !changed {
		return err
	}
	if err := platform.MkdirAll(c.dir, 0o700); err != nil {
		return err
	}
	unlock, err := c.lockMessages(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	m, changed, err := merge()
	if err != nil || !changed {
		return err
	}
	if len(m) > maxCachedMessages {
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys[:len(m)-maxCachedMessages] {
			delete(m, k)
		}
	}
	if err := c.writeJSON("messages.json", m); err != nil {
		return err
	}
	sweepStateTemps(c.dir, time.Now())
	return nil
}

// configParseError is a TOML failure that names the file and, when the
// decoder reported one, the line. Decoder text is never kept: it quotes the
// bytes being read, and those bytes can be a credential.
type configParseError struct {
	file string
	line int
}

func (e *configParseError) Error() string {
	if e.line > 0 {
		return fmt.Sprintf("%s: parse error at line %d", e.file, e.line)
	}
	return e.file + ": parse error"
}

func configParseErr(path string, err error) error {
	if err == nil {
		return nil
	}
	file := "config.toml"
	if path != "" {
		file = filepath.Base(path)
	}
	return &configParseError{file: file, line: tomlErrorLine(err)}
}

func tomlErrorLine(err error) int {
	var pe toml.ParseError
	if !errors.As(err, &pe) {
		return 0
	}
	if pe.Position.Line > 0 {
		return pe.Position.Line
	}
	return pe.Line
}

// enrolRewritten runs when an enrolment has made its text anew from an edit that
// another program saved. Tests replace it.
var enrolRewritten = func() {}

// enrolSaveLimit is how long an enrolment waits for a config file that another
// process has open: the hub issues the secret once. Tests shorten it.
var enrolSaveLimit = 10 * time.Second

// saveConfigDurable is the enrollment commit boundary. Other config and cache
// writers retain their existing semantics.
func saveConfigDurable(path string, c Config) error {
	return saveConfigDurableIf(path, c, nil)
}

// saveConfigDurableIf is saveConfigDurable with a check for platform.ReplaceIf,
// which can call rewrite to save another config instead.
func saveConfigDurableIf(path string, c Config, check func(rewrite func(Config) error) error) error {
	if err := makeConfigDirectoryDurable(filepath.Dir(path)); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	f, err := platform.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if err = writeConfigTo(f, c); err != nil {
		return err
	}
	var recheck func() error
	if check != nil {
		recheck = func() error {
			return check(func(c Config) error {
				f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_TRUNC, 0)
				if err != nil {
					return err
				}
				return writeConfigTo(f, c)
			})
		}
	}
	if err = platform.ReplaceIf(tmp, path, enrolSaveLimit, recheck); err != nil {
		return err
	}
	return syncDir(dir)
}

// syncDir makes the save of an enrolment durable. Tests replace it.
var syncDir = platform.SyncDir

// writeConfigTo writes c to f durably and closes it.
func writeConfigTo(f *os.File, c Config) error {
	raw, err := encodeConfig(c)
	if err != nil {
		f.Close()
		return err
	}
	return writeSynced(f, raw)
}

// writeSynced writes raw to f durably and closes it. Tests replace it.
var writeSynced = func(f *os.File, raw []byte) error {
	_, err := f.Write(raw)
	if err == nil {
		err = platform.SyncFile(f)
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	return err
}

// enrolProfileRoom is more than one profile takes in the config.
const enrolProfileRoom = 4 << 10

// reserveForEnrol takes the disk space that c, the config at path, needs with one
// more profile, and that saveEnrolled needs to keep the bytes seen, from which c was
// made; an edit that it must keep as well has no room here. An invitation is redeemed only while it is held, and release gives it to the
// save.
func reserveForEnrol(path string, seen []byte, c Config) (release func(), err error) {
	raw, err := encodeConfig(c)
	if err != nil {
		return nil, err
	}
	// A file system that compresses would store zeros without using the space.
	space := make([]byte, len(seen)+len(raw)+enrolProfileRoom)
	if _, err := rand.Read(space); err != nil {
		return nil, err
	}
	dir, prefix := filepath.Dir(path), filepath.Base(path)+".enrol-reserve-"
	// The caller holds the config lock, so these are of enrolments that were killed.
	files, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, old := range files {
		if strings.HasPrefix(old.Name(), prefix) {
			os.Remove(filepath.Join(dir, old.Name()))
		}
	}
	f, err := platform.CreateTemp(dir, prefix+"*")
	if err != nil {
		return nil, err
	}
	if err := writeNewFile(f, space); err != nil {
		return nil, err
	}
	return sync.OnceFunc(func() { os.Remove(f.Name()) }), nil
}

// enrolBackupTime names the backups of an enrolment. Tests replace it.
var enrolBackupTime = time.Now

// backupForEnrol writes raw, the config at path, to a new private file beside it.
// Profile edits overwrite config.toml.bak, and this can become the only copy of a
// secret, so every enrolment has a file of its own.
func backupForEnrol(path string, raw []byte) (string, error) {
	base := path + ".enrol-" + enrolBackupTime().UTC().Format("20060102T150405Z")
	name := base + ".bak"
	for n := 2; ; n++ {
		f, err := platform.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if os.IsExist(err) && n <= 100 {
			name = fmt.Sprintf("%s-%d.bak", base, n)
			continue
		}
		if err != nil {
			return "", err
		}
		if err := writeNewFile(f, raw); err != nil {
			return "", err
		}
		dir, err := os.Open(filepath.Dir(path))
		if err == nil {
			err = platform.SyncDir(dir)
			dir.Close()
		}
		if err != nil {
			os.Remove(f.Name())
			return "", err
		}
		return f.Name(), nil
	}
}

// writeNewFile is writeSynced for a file that a failure must not leave behind.
func writeNewFile(f *os.File, raw []byte) error {
	err := writeSynced(f, raw)
	if err != nil {
		os.Remove(f.Name())
	}
	return err
}

// saveEnrolled adds an enrolled profile to c, which was made from the bytes
// seen, and saves it. When another program has changed the file since then, the
// profile goes into that version instead: neither the edit nor the secret can be
// had again. A version that is no TOML, or that has a new secret in that profile, is
// kept in the file aside. An empty file is one that a program began to save, and
// counts like a missing one. A program that is still writing can be met later than
// that: when that version lacks a secret that seen had in another profile, seen is
// kept in the file before, which is backup if that has it already. A secret that is
// new in the part still to be written cannot be missed, and is lost. So is one that
// only aside had, when the version met next is half-written. The files left were
// needed for a while and could not be deleted.
func saveEnrolled(path string, seen []byte, c Config, name string, p Profile, backup string) (aside, before string, left []string, err error) {
	first, known := seen, c.Profiles[name].Secret
	var had []string
	for other, old := range c.Profiles {
		if other != name && old.Secret != "" {
			had = append(had, old.Secret)
		}
	}
	c.Profiles[name] = p
	drop := func() {
		for _, file := range []string{aside, before} {
			if file == "" || file == backup {
				continue
			}
			if e := os.Remove(file); e != nil && !errors.Is(e, fs.ErrNotExist) {
				left = append(left, file)
			}
		}
		aside, before = "", ""
	}
	next, made := c, true // what is to be saved, and that it was made from seen
	err = saveConfigDurableIf(path, c, func(rewrite func(Config) error) error {
		now, err := platform.ReadSettled(path)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		empty := len(bytes.TrimSpace(now)) == 0
		if made && (empty || bytes.Equal(now, seen)) {
			return nil
		}
		if !empty {
			drop() // of an earlier attempt, which may have met a half-written file
			next, err = parseConfig(path, now)
			lost := next.Profiles[name].Secret
			if err != nil || lost != "" && lost != known {
				if aside, err = keepAside(path, ".edited-*", now); err != nil {
					return err
				}
			}
			if next.Profiles == nil {
				next = c
			}
			if lacksSecret(next, had) {
				if before = backup; backup == "" {
					if before, err = keepAside(path, ".before-*", first); err != nil {
						return err
					}
				}
			}
			next.Profiles[name] = p
		}
		made = false
		if err := rewrite(next); err != nil {
			return err
		}
		made, seen = true, now
		enrolRewritten()
		return platform.ErrChanging // the file can have changed during the rewrite
	})
	if err != nil {
		// The save can fail after the file was replaced, and then they are needed.
		if now, e := loadConfig(path); e == nil && now.Profiles[name].Secret != p.Secret {
			drop()
		}
	}
	return aside, before, left, err
}

// lacksSecret reports that no profile of c has one of the secrets.
func lacksSecret(c Config, secrets []string) bool {
	for _, p := range c.Profiles {
		secrets = slices.DeleteFunc(slices.Clone(secrets), func(secret string) bool { return secret == p.Secret })
	}
	return len(secrets) > 0
}

// keepAside writes raw to a new private file beside path, named as path with suffix.
func keepAside(path, suffix string, raw []byte) (string, error) {
	f, err := platform.CreateTemp(filepath.Dir(path), filepath.Base(path)+suffix)
	if err != nil {
		return "", err
	}
	if err := writeNewFile(f, raw); err != nil {
		return "", err
	}
	return f.Name(), nil
}

// Sync each newly created directory's parent before relying on the new name.
func makeConfigDirectoryDurable(path string) error {
	st, err := os.Stat(path)
	if err == nil {
		if !st.IsDir() {
			return fmt.Errorf("config parent is not a directory")
		}
		return nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	parent := filepath.Dir(path)
	if parent == path {
		return err
	}
	if err := makeConfigDirectoryDurable(parent); err != nil {
		return err
	}
	if err := platform.MkdirAll(path, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	dir, err := os.Open(parent)
	if err != nil {
		return err
	}
	defer dir.Close()
	return platform.SyncDir(dir)
}
