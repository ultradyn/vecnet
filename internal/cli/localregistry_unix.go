//go:build unix

package cli

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/XertroV/vecnet/internal/platform"
	"golang.org/x/sys/unix"
)

var localRegistryEUID = os.Geteuid

func localRegistryCheck(f *os.File, directory, private bool) error {
	info, err := f.Stat()
	if err != nil {
		return err
	}
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		return err
	}
	if int(st.Uid) != localRegistryEUID() {
		return &localUnsafeStateError{path: f.Name(), problem: "is owned by another user; run vecnet as that user, or change the owner"}
	}
	special := info.Mode()&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky) != 0
	if directory {
		problem, mode := "is writable by its group or others", "go-w"
		if private {
			problem, mode = "must be accessible only to you (0700)", "700"
		}
		if !info.IsDir() || special || info.Mode().Perm()&0022 != 0 || private && info.Mode().Perm() != 0700 {
			if special {
				problem = "has a setuid, setgid or sticky bit"
				// GNU chmod keeps a directory's setgid bit under a numeric mode.
				mode = "ug-s,-t," + strings.Replace(mode, "700", "u=rwx,go=", 1)
			}
			return &localUnsafeStateError{path: f.Name(), problem: problem, fix: "chmod " + mode + " " + hookShellWord(f.Name())}
		}
	} else if !info.Mode().IsRegular() || special || info.Mode().Perm() != 0600 || st.Nlink != 1 {
		return &localUnsafeStateError{path: f.Name(), problem: "must be a single-link, owner-only regular file (0600)"}
	}
	return nil
}

// Only HOME may have absent ancestors. Once opened, all state components are
// traversed relative to pinned descriptors, with no symlinks followed.
func localRegistryHome(home string, create bool) (*os.File, error) {
	fd, err := unix.Open(home, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) && create {
		parent, err := localRegistryHome(filepath.Dir(home), true)
		if err != nil {
			return nil, err
		}
		defer parent.Close()
		if err := unix.Mkdirat(int(parent.Fd()), filepath.Base(home), 0700); err != nil && !errors.Is(err, unix.EEXIST) {
			return nil, err
		}
		if err := platform.SyncFile(parent); err != nil {
			return nil, err
		}
		fd, err = unix.Openat(int(parent.Fd()), filepath.Base(home), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), home)
	if err := localRegistryCheck(f, true, false); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}
func localRegistryOpen(home string, create bool) (*os.File, error) {
	dir, err := localRegistryHome(home, create)
	if err != nil {
		return nil, err
	}
	for _, name := range []string{".local", "state", "vecnet", "projects"} {
		if create {
			err := unix.Mkdirat(int(dir.Fd()), name, 0700)
			if err != nil && !errors.Is(err, unix.EEXIST) {
				dir.Close()
				return nil, err
			}
			if err == nil {
				if err := platform.SyncFile(dir); err != nil {
					dir.Close()
					return nil, err
				}
			}
		}
		fd, err := unix.Openat(int(dir.Fd()), name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		nextName := filepath.Join(dir.Name(), name)
		dir.Close()
		if err != nil {
			return nil, err
		}
		dir = os.NewFile(uintptr(fd), nextName)
		if err := localRegistryCheck(dir, true, name == "projects"); err != nil {
			dir.Close()
			return nil, err
		}
	}
	return dir, nil
}
func localRegistryFile(dir *os.File, name string, flags int) (*os.File, error) {
	if !localRegistryName(name) {
		return nil, fmt.Errorf("invalid local state file name")
	}
	for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(time.Millisecond) {
		fd, err := unix.Openat(int(dir.Fd()), name, flags|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0600)
		if err != nil {
			return nil, err
		}
		f := os.NewFile(uintptr(fd), filepath.Join(dir.Name(), name))
		err = localRegistryCheck(f, false, true)
		if err == nil {
			return f, nil
		}
		// Without a link left, the file is being replaced. The name can go on
		// leading to it for 100 ms on a loaded machine.
		var st unix.Stat_t
		replaced := unix.Fstat(int(f.Fd()), &st) == nil && st.Nlink == 0
		f.Close()
		if !replaced || time.Now().After(deadline) {
			return nil, err
		}
	}
}
func localRegistryLock(ctx context.Context, dir *os.File) (func(), error) {
	return localRegistryNamedLock(ctx, dir, "inventory.lock")
}
func localRegistryNamedLock(ctx context.Context, dir *os.File, name string) (func(), error) {
	if !localRegistryName(name) {
		return nil, fmt.Errorf("invalid local state lock name")
	}
	f, err := localRegistryFile(dir, name, unix.O_RDWR|unix.O_CREAT)
	if err != nil {
		return nil, err
	}
	for {
		if err := ctx.Err(); err != nil {
			f.Close()
			return nil, err
		}
		err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			return func() { unix.Flock(int(f.Fd()), unix.LOCK_UN); f.Close() }, nil
		}
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EAGAIN) && !errors.Is(err, unix.EINTR) {
			f.Close()
			return nil, err
		}
		timer := time.NewTimer(10 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			f.Close()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}
func localRegistryAtomic(dir *os.File, target string, raw []byte) error {
	if !localRegistryName(target) {
		return fmt.Errorf("invalid local state file name")
	}
	existing, err := localRegistryFile(dir, target, unix.O_RDONLY)
	if err == nil {
		existing.Close()
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return err
	}
	name := ".tmp-" + hex.EncodeToString(nonce[:])
	f, err := localRegistryFile(dir, name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL)
	if err != nil {
		return err
	}
	defer unix.Unlinkat(int(dir.Fd()), name, 0)
	if _, err = f.Write(raw); err == nil {
		err = platform.SyncFile(f)
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err := unix.Renameat(int(dir.Fd()), name, int(dir.Fd()), target); err != nil {
		return err
	}
	return platform.SyncFile(dir)
}

func localRegistryName(name string) bool {
	return name != "" && name != "." && name != ".." && len(name) <= 128 && !strings.ContainsAny(name, "/\\\x00\r\n") && !strings.ContainsFunc(name, func(c rune) bool { return c < 32 || c > 126 })
}

func localRegistryArtifact(path string) (*os.File, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), path), nil
}
