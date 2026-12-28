package cli

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/XertroV/vecnet/internal/platform"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"time"
)

// launcherManaged is ownership evidence, separate from the runtime's five-path
// manifest. It contains no credential or mutable job/authority state.
type launcherManaged struct {
	Schema           int               `json:"schema"`
	ConfigPath       string            `json:"config_path"`
	Profile          string            `json:"profile"`
	UnitPath         string            `json:"unit_path"`
	ManifestPath     string            `json:"manifest_path"`
	DataPath         string            `json:"data_path"`
	VecnetConfig     string            `json:"vecnet_config"`
	Home             string            `json:"home"`
	Path             string            `json:"path"`
	Node             string            `json:"node"`
	PublicBin        string            `json:"public_bin"`
	PublicBinDefault bool              `json:"public_bin_default"`
	Source           string            `json:"source"`
	SourceDefault    bool              `json:"source_default"`
	UnitSHA256       string            `json:"unit_sha256"`
	ManifestSHA256   string            `json:"manifest_sha256"`
	ConfigSHA256     string            `json:"config_sha256"`
	Version          string            `json:"version"`
	BinarySHA256     string            `json:"binary_sha256"`
	ProjectRoots     []string          `json:"project_roots"`
	Assets           map[string]string `json:"assets"`
	Runtime          launcherInstall   `json:"runtime"`
}

func launcherHash(raw []byte) string { h := sha256.Sum256(raw); return hex.EncodeToString(h[:]) }
func launcherManagedJSON(value any) []byte {
	raw, _ := json.MarshalIndent(value, "", "  ")
	return append(raw, '\n')
}
func launcherDecode(raw []byte, value any) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(value); err != nil {
		return err
	}
	if err := d.Decode(new(any)); err != io.EOF {
		return errors.New("unexpected trailing launcher metadata")
	}
	// Reject duplicate keys, including nested objects, before any mutation.
	d = json.NewDecoder(bytes.NewReader(raw))
	var walk func() error
	walk = func() error {
		tok, err := d.Token()
		if err != nil {
			return err
		}
		delim, ok := tok.(json.Delim)
		if !ok {
			return nil
		}
		switch delim {
		case '{':
			seen := map[string]bool{}
			for d.More() {
				k, e := d.Token()
				if e != nil {
					return e
				}
				key, ok := k.(string)
				if !ok || seen[key] {
					return errors.New("duplicate launcher metadata key")
				}
				seen[key] = true
				if e = walk(); e != nil {
					return e
				}
			}
		case '[':
			for d.More() {
				if e := walk(); e != nil {
					return e
				}
			}
		default:
			return errors.New("invalid launcher metadata")
		}
		_, err = d.Token()
		return err
	}
	return walk()
}

func launcherManagedRead(root *launcherRoot, name string) ([]byte, error) {
	raw, err := launcherReadOwned(root, name, true)
	if err != nil {
		return nil, err
	}
	info, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if launcherCheckMode(root, name, info, 0o600) != nil || len(raw) > 16<<20 {
		return nil, errors.New("launcher managed file requires mode0600 and bounded size")
	}
	return raw, nil
}
func launcherSyncDir(root *launcherRoot) error {
	f, e := root.Open(".")
	if e != nil {
		return e
	}
	defer f.Close()
	return platform.SyncDir(f)
}

const (
	launcherManagedTemp   = ".vecnet-managed-"
	launcherImmutableTemp = ".vecnet-immutable-"
	launcherTempPruneAge  = time.Hour
)

func launcherTempMatch(name string, prefixes ...string) bool {
	for _, prefix := range prefixes {
		rest, ok := strings.CutPrefix(name, prefix)
		if !ok || len(rest) != 24 {
			continue
		}
		hexOK := true
		for _, c := range rest {
			if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
				hexOK = false
				break
			}
		}
		if hexOK {
			return true
		}
	}
	return false
}

// launcherPruneTempFiles removes stale dot-prefixed temporary files left behind
// by an interrupted write. Only regular, unlinked files owned by this user that
// match vecnet's exact prefix+hex pattern and are older than an hour are removed.
func launcherPruneTempFiles(root *launcherRoot, prefixes ...string) {
	dir, err := root.Open(".")
	if err != nil {
		return
	}
	entries, err := dir.ReadDir(-1)
	dir.Close()
	if err != nil {
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		if !launcherTempMatch(name, prefixes...) {
			continue
		}
		info, err := root.Lstat(name)
		if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		if time.Since(info.ModTime()) < launcherTempPruneAge {
			continue
		}
		if runtime.GOOS == "windows" {
			if platform.CheckPath(filepath.Join(root.Name(), name), false, true) != nil {
				continue
			}
		} else {
			uid, links, ok := launcherFileIdentity(info)
			if !ok || uid != os.Geteuid() || links != 1 {
				continue
			}
		}
		_ = root.Remove(name)
	}
}

// Every rename that authorizes a later publication is durable before returning.
func launcherDurableWrite(root *launcherRoot, name string, raw []byte, mode fs.FileMode) error {
	return launcherDurableWriteIf(root, name, raw, mode, nil)
}
func launcherDurableWriteIf(root *launcherRoot, name string, raw []byte, mode fs.FileMode, check func() error) error {
	if _, err := launcherReadOwned(root, name, true); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	tmp := launcherTempName(launcherManagedTemp)
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	defer root.Remove(tmp)
	_, err = f.Write(raw)
	if err == nil {
		err = launcherSetMode(f, mode)
	}
	if err == nil {
		err = platform.SyncFile(f)
	}
	closeErr := f.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err = root.RenameIf(tmp, name, check); err != nil {
		return err
	}
	return launcherSyncDir(root)
}

func launcherSnapshotInventory(snapshot string) (map[string]string, error) {
	root, err := launcherOpenDir(snapshot, snapshot, false)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	hashes := map[string]string{}
	err = fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		info, e := root.Lstat(name)
		if e != nil {
			return e
		}
		if e = launcherCheckInfo(root, name, info, entry.IsDir(), true); e != nil {
			return e
		}
		if entry.IsDir() {
			return nil
		}
		raw, e := launcherManagedRead(root, name)
		if e != nil {
			return e
		}
		hashes[filepath.ToSlash(name)] = launcherHash(raw)
		return nil
	})
	return hashes, err
}

// launcherProjects reads the launcher's config and the roots of its projects. A
// project that was deleted is left out with a warning, unless none remains.
func (a *app) launcherProjects(root *launcherRoot, p launcherPaths) (config []byte, roots []string, err error) {
	config, err = launcherManagedRead(root, filepath.Base(p.Config))
	if err != nil {
		return nil, nil, err
	}
	var cfg struct {
		Projects map[string]struct {
			RepoRoot string `json:"repo_root"`
			Scratch  bool   `json:"scratch"`
		} `json:"projects"`
	}
	if err = json.Unmarshal(config, &cfg); err != nil {
		return nil, nil, err
	}
	roots = []string{}
	var missing error
	for _, alias := range slices.Sorted(maps.Keys(cfg.Projects)) {
		project := cfg.Projects[alias]
		if project.Scratch {
			continue
		}
		worker := *a
		worker.localProjectRoot = project.RepoRoot
		identity, e := worker.localProjectIdentity()
		if errors.Is(e, os.ErrNotExist) {
			missing = fmt.Errorf("launcher project %s is missing: %w", alias, e)
			a.warn("%v; it is left out until you restore it and install the launcher again", missing)
			continue
		}
		if e != nil {
			return nil, nil, e
		}
		if !slices.Contains(roots, identity.Root) {
			roots = append(roots, identity.Root)
		}
	}
	if missing != nil && len(roots) == 0 {
		return nil, nil, missing
	}
	sort.Strings(roots)
	return config, roots, nil
}

func (a *app) registerLauncherInstallation(p launcherPaths, m launcherInstall, unit, config []byte, roots []string, vecnetConfig, searchPath, publicBin string, publicBinDefault, sourceDefault bool) error {
	root, err := launcherOpenDir(filepath.Dir(p.Manifest), filepath.Dir(p.Manifest), false)
	if err != nil {
		return err
	}
	defer root.Close()
	manifest, err := launcherManagedRead(root, filepath.Base(p.Manifest))
	if err != nil {
		return err
	}
	bin, err := os.ReadFile(m.VecnetBin)
	if err != nil {
		return err
	}
	assets, err := launcherSnapshotInventory(m.Snapshot)
	if err != nil {
		return err
	}
	meta := launcherManaged{Schema: 1, ConfigPath: p.Config, Profile: p.Name, UnitPath: p.Unit, ManifestPath: p.Manifest, DataPath: p.Data, VecnetConfig: vecnetConfig, Home: platform.Home(a.getenv), Path: searchPath, Node: m.Node, PublicBin: publicBin, PublicBinDefault: publicBinDefault, Source: m.Source, SourceDefault: sourceDefault, UnitSHA256: launcherHash(unit), ManifestSHA256: launcherHash(manifest), ConfigSHA256: launcherHash(config), Version: localSoftwareVersion(), BinarySHA256: launcherHash(bin), ProjectRoots: roots, Assets: assets, Runtime: m}
	// Explicit installation is the adoption boundary. Refuse an unsafe sibling;
	// never use runtime state or a service name alone as ownership evidence.
	if err = launcherDurableWrite(root, "managed.json", launcherManagedJSON(meta), 0o600); err != nil {
		return err
	}
	_ = root.Remove(launcherDeferredFile)
	// A repair that did not finish is about the installation that this one
	// replaces, and would refuse every later repair.
	if err = root.Remove("repair-pending.json"); err == nil {
		err = launcherSyncDir(root)
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	now := time.Now()
	for _, projectRoot := range roots {
		worker := *a
		worker.localProjectRoot = projectRoot
		if _, err = worker.observeLocalProject(meta.Version, now); err != nil {
			return fmt.Errorf("observe launcher project: %w", err)
		}
		if err = worker.registerLocalArtifactForProject(projectRoot, filepath.Join(filepath.Dir(p.Manifest), "managed.json"), "launcher-profile", meta.Version, now); err != nil {
			return err
		}
	}
	return nil
}
