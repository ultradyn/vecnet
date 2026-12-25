//go:build !linux && !windows

package localruntime

import (
	"context"
	"errors"
	"os"
)

func owned(st os.FileInfo) error { return nil }

var eachProcess = func(context.Context, func(string)) error {
	return errors.New("cannot list the running processes")
}

func lock(ctx context.Context, path string) (func(), error) {
	return nil, errors.New("managed delivery activation requires Linux user systemd")
}
