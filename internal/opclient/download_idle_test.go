package opclient

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// tickingBody yields one byte per interval until left runs out, or the
// request ends.
type tickingBody struct {
	ctx   context.Context
	left  int
	every time.Duration
}

func (b *tickingBody) Read(p []byte) (int, error) {
	if b.left == 0 {
		return 0, io.EOF
	}
	select {
	case <-b.ctx.Done():
		return 0, b.ctx.Err()
	case <-time.After(b.every):
	}
	b.left--
	p[0] = 'x'
	return 1, nil
}
func (*tickingBody) Close() error { return nil }

func TestBlobDownloadHasAnIdleLimitOnly(t *testing.T) {
	for _, tt := range []struct {
		name    string
		headers time.Duration // wait before the response headers
		every   time.Duration // wait before each of the 90 bytes
		took    time.Duration
		stalled bool
	}{
		{"slow but moving", time.Second, time.Second, 91 * time.Second, false},
		{"no headers", time.Hour, time.Second, 35 * time.Second, true},
		{"silent body", 10 * time.Second, time.Hour, 45 * time.Second, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := New("https://hub.example", "secret")
				c.hc.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
					if r.Header.Get("Authorization") != "Bearer secret" || r.Header.Get("Accept") != "application/json" {
						t.Errorf("headers %v", r.Header)
					}
					select {
					case <-r.Context().Done():
						return nil, r.Context().Err()
					case <-time.After(tt.headers):
					}
					return &http.Response{StatusCode: http.StatusOK, ContentLength: -1, Header: http.Header{"Content-Type": {"text/plain"}}, Body: &tickingBody{r.Context(), 90, tt.every}, Request: r}, nil
				})
				c.uploadHC.Transport = c.hc.Transport
				start := time.Now()
				data, media, err := c.Blob(t.Context(), "hash", 100)
				if took := time.Since(start); took != tt.took {
					t.Errorf("took %s, want %s", took, tt.took)
				}
				if tt.stalled {
					if err == nil || data != nil || !strings.Contains(err.Error(), "stalled") {
						t.Fatalf("got %d bytes, error %v, want a stalled download", len(data), err)
					}
					return
				}
				if err != nil || string(data) != strings.Repeat("x", 90) || media != "text/plain" {
					t.Fatalf("got %d bytes of %q, error %v", len(data), media, err)
				}
			})
		})
	}
}

func TestBlobDownloadKeepsCallerCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New("https://hub.example", "secret")
		c.hc.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, ContentLength: -1, Header: http.Header{}, Body: &tickingBody{r.Context(), 90, time.Hour}, Request: r}, nil
		})
		c.uploadHC.Transport = c.hc.Transport
		ctx, cancel := context.WithCancel(t.Context())
		time.AfterFunc(time.Second, cancel)
		if _, _, err := c.Blob(ctx, "hash", 100); !errors.Is(err, context.Canceled) || strings.Contains(err.Error(), "stalled") {
			t.Fatalf("error %v, want the caller's cancellation", err)
		}
	})
}

// brokenBody sends its text and then fails as a lost connection does.
type brokenBody struct {
	io.Reader
	err error
}

func (b brokenBody) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	if err == io.EOF {
		err = b.err
	}
	return n, err
}
func (brokenBody) Close() error { return nil }

func TestBlobDownloadCutOffSaysTryAgain(t *testing.T) {
	lost := errors.New("http2: client connection lost")
	// With a limit of 4 bytes the loss is met by the read that looks for more.
	for _, max := range []int64{100, 4} {
		c := New("https://hub.example", "secret")
		c.uploadHC.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, ContentLength: -1, Header: http.Header{}, Body: brokenBody{strings.NewReader("part"), lost}, Request: r}, nil
		})
		data, _, err := c.Blob(t.Context(), "hash", max)
		if data != nil || !errors.Is(err, lost) {
			t.Fatalf("limit %d: got %q, error %v, want the lost connection", max, data, err)
		}
		if !strings.Contains(err.Error(), "try again") || strings.Contains(err.Error(), "http2") {
			t.Errorf("limit %d: error %q does not say what to do", max, err)
		}
	}
}

func TestBlobDownloadLostBeforeHeadersSaysTryAgain(t *testing.T) {
	lost := errors.New("http2: client connection lost")
	const sha = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	for name, opts := range map[string]BlobOptions{"hub": {}, "direct": {BlobID: "blo_00000000000000000000000001"}} {
		t.Run(name, func(t *testing.T) {
			c := New("https://hub.example", "secret")
			c.uploadHC.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, lost })
			_, _, err := c.BlobWithOptions(t.Context(), sha, 100, opts)
			if !errors.Is(err, lost) || !strings.Contains(err.Error(), "try again") || strings.Contains(err.Error(), "http2") {
				t.Fatalf("error %v, want the lost connection and what to do", err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			c.uploadHC.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
				cancel()
				return nil, ctx.Err()
			})
			_, _, err = c.BlobWithOptions(ctx, sha, 100, opts)
			if !errors.Is(err, context.Canceled) || strings.Contains(err.Error(), "try again") {
				t.Fatalf("error %v, want only the caller's cancellation", err)
			}
		})
	}
}

func TestDirectDownloadHasAnIdleLimitOnly(t *testing.T) {
	const id = "blo_00000000000000000000000001"
	sha := fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Repeat("x", 90))))
	for _, tt := range []struct {
		name    string
		every   time.Duration
		took    time.Duration
		stalled bool
	}{
		// Discovery and the grant take 20 s each, so together over the limit.
		{"slow but moving", time.Second, 130 * time.Second, false},
		{"silent body", time.Hour, 75 * time.Second, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				old := http.DefaultTransport
				defer func() { http.DefaultTransport = old }()
				http.DefaultTransport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
					resp := &http.Response{StatusCode: http.StatusOK, ContentLength: -1, Header: http.Header{}, Request: r}
					if r.URL.Host == "files.example" {
						resp.Body = &tickingBody{r.Context(), 90, tt.every}
						return resp, nil
					}
					time.Sleep(20 * time.Second)
					answer := `{"backend":"r2","max_size":100,"checksum_profile":"sha256","download_origins":["https://files.example"]}`
					if r.URL.Path != "/v1/blob-capabilities" {
						answer = fmt.Sprintf(`{"blob_id":%q,"sha256":%q,"sha256_verified":true,"integrity":{"algorithm":"sha256","value":%q,"verified":true},"size":90,"url":"https://files.example/x","method":"GET","media_type":"text/plain","expires_at":%q}`,
							id, sha, sha, time.Now().Add(5*time.Minute).UTC().Format(time.RFC3339))
					}
					resp.Body = io.NopCloser(strings.NewReader(answer))
					return resp, nil
				})
				start := time.Now()
				data, media, err := New("https://hub.example", "secret").BlobWithOptions(t.Context(), sha, 100, BlobOptions{BlobID: id})
				if took := time.Since(start); took != tt.took {
					t.Errorf("took %s, want %s", took, tt.took)
				}
				if tt.stalled {
					if err == nil || data != nil || !strings.Contains(err.Error(), "stalled") {
						t.Fatalf("got %d bytes, error %v, want a stalled download", len(data), err)
					}
					return
				}
				if err != nil || len(data) != 90 || media != "text/plain" {
					t.Fatalf("got %d bytes of %q, error %v", len(data), media, err)
				}
			})
		})
	}
}
