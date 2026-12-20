//go:build !unix && !windows

package cli

import (
	"io"
	"os"
)

func hookAuditWrite(w io.Writer, data []byte) {
	if f, ok := w.(*os.File); ok {
		info, err := f.Stat()
		if err != nil || info.Mode()&os.ModeNamedPipe != 0 {
			return
		}
	}
	_, _ = w.Write(data)
}
