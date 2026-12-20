package cli

import (
	"io"
	"os"

	"golang.org/x/sys/windows"
)

func hookAuditWrite(w io.Writer, data []byte) {
	if f, ok := w.(*os.File); ok {
		// An inherited Windows pipe can be synchronous and shared with
		// other writers; a quota check cannot guarantee a bounded write.
		typ, err := windows.GetFileType(windows.Handle(f.Fd()))
		if err != nil || typ == windows.FILE_TYPE_PIPE {
			return
		}
	}
	_, _ = w.Write(data)
}
