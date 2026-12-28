package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	launcherPruneLimit = 2 * time.Second
	// Another profile may be installing a copy that no unit names yet.
	launcherPruneAge = 24 * time.Hour
)

var launcherCopyName = regexp.MustCompile(`[0-9a-f]{64}`)

// launcherPruneBinaries removes old private copies of the CLI. All launchers of
// this user share them, so one that any unit, record or process names stays. So do
// the copy with the digest before, which ran until now, and the newest of the
// others. Nothing is reported: what cannot be judged or removed now is left for the
// next upgrade.
func launcherPruneBinaries(ctx context.Context, meta launcherManaged, before string) {
	ctx, cancel := context.WithTimeout(ctx, launcherPruneLimit)
	defer cancel()
	used := map[string]bool{before: true}
	note := func(raw []byte) {
		for _, name := range launcherCopyName.FindAll(raw, -1) {
			used[string(name)] = true
		}
	}
	units, err := os.ReadDir(filepath.Dir(meta.UnitPath))
	if err != nil {
		return
	}
	var records []string
	for _, unit := range units {
		if strings.HasPrefix(unit.Name(), "vecnet-launcher-") {
			records = append(records, filepath.Join(filepath.Dir(meta.UnitPath), unit.Name()))
		}
	}
	profilesDir := filepath.Dir(filepath.Dir(meta.ConfigPath))
	profiles, err := os.ReadDir(profilesDir)
	if err != nil {
		return
	}
	for _, entry := range profiles {
		if !strings.HasPrefix(entry.Name(), "p-") {
			continue
		}
		dir := filepath.Join(profilesDir, entry.Name())
		info, err := os.Stat(dir)
		if err != nil {
			return
		}
		if !info.IsDir() {
			continue
		}
		for _, name := range []string{"managed.json", "install.json", "repair-pending.json"} {
			records = append(records, filepath.Join(dir, name))
		}
	}
	for _, path := range records {
		raw, err := os.ReadFile(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return
		}
		note(raw)
		if filepath.Base(path) == "repair-pending.json" {
			// Its files are encoded there.
			var intent launcherRepairIntent
			if json.Unmarshal(raw, &intent) != nil {
				return
			}
			for _, raw := range [][]byte{intent.OldMetadata, intent.NewMetadata, intent.OldManifest, intent.NewManifest, intent.OldUnit, intent.NewUnit} {
				note(raw)
			}
		}
	}
	if !launcherProcessTexts(ctx, meta.DataPath, note) {
		return
	}
	bin, err := launcherOpenDir(filepath.Join(meta.DataPath, "bin"), meta.DataPath, false)
	if err != nil {
		return
	}
	defer bin.Close()
	dir, err := bin.Open(".")
	if err != nil {
		return
	}
	entries, err := dir.ReadDir(-1)
	dir.Close()
	if err != nil {
		return
	}
	type copied struct {
		name    string
		changed time.Time
	}
	var old []copied
	newest := -1
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil || !info.IsDir() || used[entry.Name()] {
			continue
		}
		if len(entry.Name()) == 64 && launcherCopyName.MatchString(entry.Name()) {
			old = append(old, copied{entry.Name(), info.ModTime()})
			if newest < 0 || info.ModTime().After(old[newest].changed) {
				newest = len(old) - 1
			}
		} else if strings.HasPrefix(entry.Name(), launcherCopyTemp) && time.Since(info.ModTime()) >= launcherPruneAge {
			_ = bin.RemoveAll(entry.Name())
		}
	}
	for i, c := range old {
		if i == newest || time.Since(c.changed) < launcherPruneAge || ctx.Err() != nil {
			continue
		}
		// Under its own name a copy is whole or gone: with the file missing it
		// would stop every return to that version.
		gone := launcherTempName(launcherCopyTemp)
		if bin.Rename(c.name, gone) == nil {
			_ = bin.RemoveAll(gone)
		}
	}
}

// launcherEnvironment reads the environment of a launcher process. It holds secrets
// of whoever started a process, so no other one is ever read.
var launcherEnvironment = func(pid int) ([]byte, error) {
	return os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "environ"))
}

// launcherOfData reports whether this command line runs a launcher from a snapshot
// in data.
func launcherOfData(command []byte, data string) bool {
	args := bytes.Split(command, []byte{0})
	for i, arg := range args[:len(args)-1] {
		name, ok := strings.CutPrefix(string(arg), filepath.Join(data, "snapshots")+string(filepath.Separator))
		if digest, rest, _ := strings.Cut(name, string(filepath.Separator)); ok && len(digest) == 64 && launcherCopyName.MatchString(digest) && rest == "connectors/launcher/src/main.ts" && string(args[i+1]) == "run" {
			return true
		}
	}
	return false
}

// launcherProcessTexts passes on the program and command line of each process of
// this user. A running launcher names the copy that it started with only in its
// environment, so that is read too, for the launchers of data and nothing else.
// It reports whether it saw them all.
func launcherProcessTexts(ctx context.Context, data string, note func([]byte)) bool {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return false
	}
	self := false
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		if ctx.Err() != nil {
			return false
		}
		self = self || pid == os.Getpid()
		dir := filepath.Join("/proc", entry.Name())
		if target, err := os.Readlink(filepath.Join(dir, "exe")); err == nil {
			note([]byte(target))
		}
		command, err := os.ReadFile(filepath.Join(dir, "cmdline"))
		if err != nil {
			continue
		}
		note(command)
		if launcherOfData(command, data) {
			environment, err := launcherEnvironment(pid)
			if err != nil {
				return false
			}
			note(environment)
		}
	}
	return self
}

// launcherRuns reports whether pid is a launcher that was started with the files
// and the program of meta. Only then is its environment read, which alone names
// the program.
func launcherRuns(pid int, meta launcherManaged) bool {
	if pid <= 0 {
		return false
	}
	command, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "cmdline"))
	if err != nil || !bytes.Contains(command, []byte("\x00"+strings.Join([]string{meta.Runtime.Entry, "run", "--config", meta.ConfigPath}, "\x00")+"\x00")) {
		return false
	}
	environment, err := launcherEnvironment(pid)
	return err == nil && bytes.Contains(append([]byte{0}, environment...), []byte("\x00VECNET_BIN="+meta.Runtime.VecnetBin+"\x00"))
}
