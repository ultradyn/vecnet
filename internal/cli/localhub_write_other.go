//go:build !linux

package cli

import (
	"context"
	"io"
)

// localWrite has only the {} of a silent agy run to write here: there is no local
// hub.
func localWrite(ctx context.Context, w io.Writer, data []byte) (untouched bool, err error) {
	return localPlainWrite(ctx, w, data)
}
