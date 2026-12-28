package selfupdate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"maps"
	"path"
	"slices"
	"syscall"
)

// fileError is a failed check of a package. cause is why a file could not be read,
// nil when it was read and is wrong.
type fileError struct {
	text  string
	cause error
}

func (e *fileError) Error() string { return e.text }
func (e *fileError) Unwrap() error { return e.cause }

// errDamaged is the cause when reading worked and showed another kind of file or
// other content.
var errDamaged = errors.New("not what the package has there")

func unfinished(ctx context.Context) error {
	return &fileError{"the check of the installed files did not finish", ctx.Err()}
}

// notKnown reports whether err, from a check of a package, leaves open if the package
// is whole: the time was over, or a file is there and could not be read.
func notKnown(err error) bool {
	var f *fileError
	if !errors.As(err, &f) || f.cause == nil {
		return false
	}
	// io.EOF is what ReadHead reports for an empty file.
	for _, damage := range []error{errDamaged, fs.ErrNotExist, syscall.ENOTDIR, syscall.EISDIR, io.EOF} {
		if errors.Is(f.cause, damage) {
			return false
		}
	}
	return true
}

// buildInfo is what a hub reads of a package's BUILD_INFO.json: files by their path
// in the package, each with its SHA-256. Hubs in use check later releases with it, and
// go back from one that lacks any of these fields.
type buildInfo struct {
	Version  string            `json:"version"`
	Binaries map[string]string `json:"binaries"`
	Launcher struct {
		Assets map[string]string `json:"assets"`
	} `json:"launcher"`
}

// maxInventory is far more than a BUILD_INFO.json needs, which names some 90 files.
const maxInventory = 1 << 20

// startFiles start the programs. BUILD_INFO.json does not name them.
var startFiles = []string{"bin/run.cjs", "bin/vecnet.cjs", "bin/vecnet-hub.cjs"}

// verifyFiles checks that the package at root is version and has every file that its
// BUILD_INFO.json names. It reads the whole package, about 160 MB, until ctx ends.
func verifyFiles(ctx context.Context, sys System, root, version string) error {
	raw, err := readInventory(sys, path.Join(root, "BUILD_INFO.json"))
	if err != nil {
		return failedRead("BUILD_INFO.json", "installed BUILD_INFO.json is unreadable", err)
	}
	var info buildInfo
	if err := json.Unmarshal(raw, &info); err != nil {
		return errors.New("installed BUILD_INFO.json is unreadable")
	}
	if info.Version != version || len(info.Binaries) == 0 || len(info.Launcher.Assets) == 0 {
		return errors.New("installed BUILD_INFO.json does not describe version " + version)
	}
	for _, name := range startFiles {
		_, err := regular(sys, path.Join(root, name))
		if err == nil {
			var head []byte
			if head, err = sys.ReadHead(path.Join(root, name), 1); err == nil && len(head) == 0 {
				err = errDamaged
			}
		}
		if err != nil {
			return failedRead(name, "installed package is incomplete: "+name+" is missing or empty", err)
		}
	}
	for _, files := range []map[string]string{info.Launcher.Assets, info.Binaries} {
		for _, name := range slices.Sorted(maps.Keys(files)) {
			if !fs.ValidPath(name) {
				return errors.New("installed BUILD_INFO.json names a file outside the package")
			}
			sum, err := fileSum(ctx, sys, path.Join(root, name))
			if ctx.Err() != nil {
				return unfinished(ctx)
			}
			if err == nil && sum != files[name] {
				err = errDamaged
			}
			if err != nil {
				return failedRead(name, "installed package is incomplete: "+name+" is missing or damaged", err)
			}
		}
	}
	return nil
}

// failedRead is the error for a file whose check ended with err: text if that is
// damage, or that name could not be read.
func failedRead(name, text string, err error) error {
	f := &fileError{text, err}
	if notKnown(f) {
		f.text = name + " could not be read"
	}
	return f
}

// readInventory reads a BUILD_INFO.json of at most maxInventory bytes.
func readInventory(sys System, name string) ([]byte, error) {
	fi, err := regular(sys, name)
	if err != nil {
		return nil, err
	}
	if fi.Size() > maxInventory {
		return nil, errDamaged
	}
	raw, err := sys.ReadHead(name, maxInventory+1) // it can have grown
	if err == nil && len(raw) > maxInventory {
		return nil, errDamaged
	}
	return raw, err
}

// regular is Stat for a file that is safe to open: a pipe can wait for ever.
func regular(sys System, name string) (fs.FileInfo, error) {
	fi, err := sys.Stat(name)
	if err == nil && !fi.Mode().IsRegular() {
		return nil, errDamaged
	}
	return fi, err
}

// fileSum is the SHA-256 of a regular file.
func fileSum(ctx context.Context, sys System, name string) (string, error) {
	if _, err := regular(sys, name); err != nil {
		return "", err
	}
	f, err := sys.Open(name)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, untilDone{ctx, f}); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// untilDone reads r until ctx ends.
type untilDone struct {
	ctx context.Context
	r   io.Reader
}

func (u untilDone) Read(p []byte) (int, error) {
	if err := u.ctx.Err(); err != nil {
		return 0, err
	}
	return u.r.Read(p)
}
