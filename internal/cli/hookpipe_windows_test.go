//go:build windows

package cli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"strconv"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestWindowsHookPipeCompleteOrNothing(t *testing.T) {
	r, w, e := os.Pipe()
	if e != nil {
		t.Fatal(e)
	}
	defer r.Close()
	defer w.Close()
	writer, ok := hookAtomicPipe(w)
	if !ok {
		t.Fatal("pipe not recognized")
	}
	data := []byte("{\"ok\":true}\n")
	if e = writer(context.Background(), data); e != nil {
		t.Fatal(e)
	}
	out := make([]byte, len(data))
	if _, e = io.ReadFull(r, out); e != nil || !bytes.Equal(out, data) {
		t.Fatalf("output %q %v", out, e)
	}
	quota, e := hookWindowsPipeRoom(w, 1)
	if e != nil || quota == 0 {
		t.Fatalf("quota %d %v", quota, e)
	}
	var n uint32
	if e = windows.WriteFile(windows.Handle(w.Fd()), bytes.Repeat([]byte{'x'}, quota), &n, nil); e != nil || int(n) != quota {
		t.Fatalf("fill %d/%d %v", n, quota, e)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Millisecond)
	defer cancel()
	if e = writer(ctx, data); e == nil {
		t.Fatal("full pipe reported successful output")
	}
	w.Close()
	all, e := io.ReadAll(r)
	if e != nil || len(all) != quota || bytes.Count(all, []byte{'x'}) != quota {
		t.Fatalf("partial output: len=%d expected=%d %v", len(all), quota, e)
	}
}

// While a read waits on an empty pipe, Windows takes its size off the free
// space it reports. The output must go out all the same: a Go or Python parent
// always has such a read waiting.
func TestWindowsHookPipeWaitingReader(t *testing.T) {
	data := bytes.Repeat([]byte{'j'}, 4000)
	for _, size := range []int{1, 512, 4096, 32768} {
		t.Run(strconv.Itoa(size), func(t *testing.T) {
			r, w, e := os.Pipe()
			if e != nil {
				t.Fatal(e)
			}
			defer r.Close()
			defer w.Close()
			empty, e := hookWindowsPipeInfo(w)
			if e != nil || empty.WriteAvailable != empty.capacity() {
				t.Fatalf("empty pipe: %+v %v", empty, e)
			}
			read := make(chan []byte, 1)
			go func() {
				var all []byte
				b := make([]byte, size)
				for len(all) < len(data) {
					n, e := r.Read(b)
					all = append(all, b[:n]...)
					if e != nil {
						break
					}
				}
				read <- all
			}()
			awaitNotice(t, func() bool {
				info, e := hookWindowsPipeInfo(w)
				return e == nil && info.WriteAvailable < info.capacity()
			}, 10*time.Second)
			writer, ok := hookAtomicPipe(w)
			if !ok {
				t.Fatal("pipe not recognized")
			}
			before, e := hookWindowsPipeMode(w)
			if e != nil {
				t.Fatal(e)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if e = writer(ctx, data); e != nil {
				w.Close()
				t.Fatalf("%v; the reader got %d bytes", e, len(<-read))
			}
			if got := <-read; !bytes.Equal(got, data) {
				t.Fatalf("read %d bytes, want %d", len(got), len(data))
			}
			if after, e := hookWindowsPipeMode(w); e != nil || after != before {
				t.Fatalf("pipe mode %+v before, %+v after, %v", before, after, e)
			}
		})
	}
}

// Unread bytes are no waiting read: the output does not fit, so none of it goes
// out, and the pipe keeps its mode.
func TestWindowsHookPipeUnreadBytes(t *testing.T) {
	r, w, e := os.Pipe()
	if e != nil {
		t.Fatal(e)
	}
	defer r.Close()
	defer w.Close()
	if _, e = w.Write(bytes.Repeat([]byte{'x'}, 600)); e != nil {
		t.Fatal(e)
	}
	before, e := hookWindowsPipeMode(w)
	if e != nil {
		t.Fatal(e)
	}
	writer, _ := hookAtomicPipe(w)
	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Millisecond)
	defer cancel()
	if e = writer(ctx, bytes.Repeat([]byte{'j'}, 4000)); !errors.Is(e, context.DeadlineExceeded) {
		t.Fatalf("err=%v, want the deadline", e)
	}
	if after, e := hookWindowsPipeMode(w); e != nil || after != before {
		t.Fatalf("pipe mode %+v before, %+v after, %v", before, after, e)
	}
	w.Close()
	if all, e := io.ReadAll(r); e != nil || !bytes.Equal(all, bytes.Repeat([]byte{'x'}, 600)) {
		t.Fatalf("read %d bytes, want the 600 from before: %v", len(all), e)
	}
}
