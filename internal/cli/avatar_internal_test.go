package cli

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"testing"
)

// net/http makes one HTTP/2 DATA frame of each read, and a PING waits for it.
func TestAvatarBodyIsReadInSmallPieces(t *testing.T) {
	data := bytes.Repeat([]byte("0123456789abcdef!"), 6000)
	req, err := newClient("https://hub.example", "secret").newRequest(context.Background(), http.MethodPut, "/v1/avatar", nil,
		rawBody{r: bytes.NewReader(data), contentType: "image/png", length: int64(len(data))})
	if err != nil {
		t.Fatal(err)
	}
	if req.ContentLength != int64(len(data)) {
		t.Errorf("Content-Length %d, want %d", req.ContentLength, len(data))
	}
	again, err := req.GetBody()
	if err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]io.Reader{"first": req.Body, "again": again} {
		var got []byte
		for buf := make([]byte, 512<<10); ; {
			n, err := body.Read(buf)
			if n > 16<<10 {
				t.Fatalf("%s: one read returned %d bytes", name, n)
			}
			got = append(got, buf[:n]...)
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
		}
		if !bytes.Equal(got, data) {
			t.Errorf("%s: the body changed", name)
		}
	}
}
