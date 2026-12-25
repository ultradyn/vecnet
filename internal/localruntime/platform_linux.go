//go:build linux

package localruntime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

func owned(st os.FileInfo) error {
	s, ok := st.Sys().(*syscall.Stat_t)
	if !ok || int(s.Uid) != os.Geteuid() {
		return errors.New("runtime path is not owned by this user")
	}
	return nil
}

// eachProcess calls visit with the program, the working directory and the command
// line of each running process, as far as this user may see them. Those of this
// user are always visible, and no other can use a private release.
var eachProcess = func(ctx context.Context, visit func(string)) error {
	entries, e := os.ReadDir("/proc")
	if e != nil {
		return e
	}
	complete := false
	for _, d := range entries {
		if e := ctx.Err(); e != nil {
			return e
		}
		pid, e := strconv.Atoi(d.Name())
		if e != nil {
			continue
		}
		complete = complete || pid == os.Getpid()
		dir := filepath.Join("/proc", d.Name())
		for _, name := range []string{"exe", "cwd"} {
			if p, e := os.Readlink(filepath.Join(dir, name)); e == nil {
				visit(p)
			}
		}
		if b, e := os.ReadFile(filepath.Join(dir, "cmdline")); e == nil {
			visit(string(b))
		}
	}
	if !complete {
		return errors.New("cannot list the running processes")
	}
	return nil
}

func lock(ctx context.Context, path string) (func(), error) {
	if e := ctx.Err(); e != nil {
		return nil, e
	}
	fd, e := unix.Open(path, unix.O_CREAT|unix.O_RDWR|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0600)
	if e != nil {
		return nil, errors.New("cannot open private runtime installation lock")
	}
	f := os.NewFile(uintptr(fd), path)
	st, e := f.Stat()
	if e != nil {
		f.Close()
		return nil, e
	}
	if !st.Mode().IsRegular() || st.Mode().Perm()&0077 != 0 {
		f.Close()
		return nil, errors.New("unsafe runtime installation lock")
	}
	if e = owned(st); e != nil {
		f.Close()
		return nil, e
	}
	for {
		e = unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB)
		if e == nil {
			return func() { _ = unix.Flock(fd, unix.LOCK_UN); _ = f.Close() }, nil
		}
		if !errors.Is(e, unix.EWOULDBLOCK) && !errors.Is(e, unix.EAGAIN) {
			f.Close()
			return nil, e
		}
		select {
		case <-ctx.Done():
			f.Close()
			return nil, ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
}
