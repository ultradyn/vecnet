package blobclient

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/blobwire"
)

const testID = "blo_00000000000000000000000001"
const abcSHA = "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestHubTransportErrors(t *testing.T) {
	for _, tc := range []struct {
		name, path   string
		upload, disk bool
	}{
		{name: "upload discovery", path: "/v1/blob-capabilities", upload: true},
		{name: "download discovery", path: "/v1/blob-capabilities"},
		{name: "upload grant", path: "/v1/blobs/uploads", upload: true},
		{name: "completion", path: "/v1/blobs/uploads/" + testID + "/complete", upload: true},
		{name: "download grant", path: "/v1/blobs/" + abcSHA + "/download"},
		{name: "disk upload", path: "/v1/blobs", upload: true, disk: true},
		{name: "disk download", path: "/v1/blobs/" + abcSHA, disk: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			original := f.client.hub.Transport
			cause := errors.New("private-transport-details")
			failures := 0
			f.client.hub.Transport = transportFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == tc.path {
					failures++
					return nil, cause
				}
				if tc.disk {
					status, body := 404, `{}`
					if r.URL.Path == "/v1/blob-capabilities" {
						status, body = 200, `{"backend":"disk","max_size":26214400}`
					}
					return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
				}
				return original.RoundTrip(r)
			})
			var err error
			if tc.upload {
				_, err = f.client.Upload(context.Background(), strings.NewReader("abc"), 3, "text/plain", "idem")
			} else {
				id := testID
				if tc.disk {
					id = ""
				}
				_, _, err = f.client.Download(context.Background(), abcSHA, id, MaxSize)
			}
			var transferErr *Error
			if !errors.As(err, &transferErr) || !transferErr.HubTransport || transferErr.Status != 0 || transferErr.Code != "blob_unavailable" {
				t.Fatal("hub failure lost its typed transport classification")
			}
			if err.Error() != "blob_unavailable" || errors.Is(err, cause) || transferErr.MovingNotice != nil {
				t.Fatal("hub transport error retained sensitive details")
			}
			if failures != 1 {
				t.Fatal("hub transport failure was retried")
			}
		})
	}
}

func TestDirectTransportErrorsAreNotHubErrors(t *testing.T) {
	for _, upload := range []bool{false, true} {
		t.Run(strconv.FormatBool(upload), func(t *testing.T) {
			f := newFixture(t)
			f.client.transfer.Transport = transportFunc(func(*http.Request) (*http.Response, error) {
				return nil, errors.New("private-provider-details")
			})
			var err error
			if upload {
				_, err = f.client.Upload(context.Background(), strings.NewReader("abc"), 3, "text/plain", "idem")
			} else {
				_, _, err = f.client.Download(context.Background(), abcSHA, testID, MaxSize)
			}
			var transferErr *Error
			if !errors.As(err, &transferErr) || transferErr.HubTransport || transferErr.Status != 0 || err.Error() != "blob_unavailable" {
				t.Fatal("direct transport failure must remain sanitized and distinct from a hub failure")
			}
		})
	}
}

type fixture struct {
	client                                             *Client
	now                                                time.Time
	direct                                             *httptest.Server
	grant                                              blobwire.DownloadGrant
	ref                                                blobwire.Ref
	putStatus, getStatus                               int
	mints, puts, completes, redirects, discovers, gets int
	grants                                             int
	hubCode                                            string
	mutate                                             func()
	capabilities                                       map[string]time.Time
	accepted                                           []int
	completion                                         *blobwire.Ref
	busy, busyGrants, retryAfter                       int    // completions and grants to refuse, and the hint they carry
	busyCode                                           string // instead of upload_busy
	body                                               string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{now: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC), body: "abc", capabilities: make(map[string]time.Time), putStatus: 200, getStatus: 200}
	verified := true
	f.ref = blobwire.Ref{BlobID: testID, SHA256: abcSHA, SHA256Verified: &verified, Integrity: &blobwire.Integrity{Algorithm: "sha256", Value: abcSHA, Verified: true}, Size: 3, RetentionClass: "keep"}
	refuse := func(w http.ResponseWriter) {
		code := f.busyCode
		if code == "" {
			code = "upload_busy"
		}
		w.WriteHeader(http.StatusTooManyRequests)
		json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": code, "details": map[string]any{"retry_after_seconds": f.retryAfter}}})
	}
	f.direct = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			t.Error("credential at direct endpoint")
		}
		if r.URL.Path == "/redirected" {
			f.redirects++
			w.WriteHeader(200)
			return
		}
		if r.Method == "PUT" {
			f.puts++
			sum := sha256.Sum256([]byte("abc"))
			if r.ContentLength != 3 || len(r.TransferEncoding) != 0 || r.Header.Get("X-Amz-Checksum-Sha256") != base64.StdEncoding.EncodeToString(sum[:]) || r.Header.Get("If-None-Match") != "*" || r.Header.Get("Content-Type") != "application/octet-stream" {
				t.Error("signed PUT contract changed")
			}
			b, _ := io.ReadAll(r.Body)
			if string(b) != "abc" {
				w.WriteHeader(400)
				return
			}
			if f.putStatus == 307 {
				w.Header().Set("Location", f.direct.URL+"/redirected")
			}
			w.WriteHeader(f.putStatus)
			return
		}
		f.gets++
		token := r.URL.Query().Get("capability")
		deadline, ok := f.capabilities[token]
		if !ok || !f.now.Before(deadline) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		mint, _ := strconv.Atoi(token)
		f.accepted = append(f.accepted, mint)
		if f.getStatus == 307 {
			w.Header().Set("Location", f.direct.URL+"/redirected")
		}
		w.WriteHeader(f.getStatus)
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		io.WriteString(w, f.body)
	}))
	t.Cleanup(f.direct.Close)
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fake-hub" {
			t.Error("missing hub auth")
		}
		switch {
		case r.URL.Path == "/v1/blob-capabilities":
			f.discovers++
			json.NewEncoder(w).Encode(map[string]any{"backend": "r2", "max_size": 25 << 20, "checksum_profile": "sha256", "download_origins": []string{f.direct.URL}})
		case r.URL.Path == "/v1/blobs/uploads":
			var req blobwire.UploadRequest
			if json.NewDecoder(r.Body).Decode(&req) != nil || req.SHA256 != abcSHA || req.Size != 3 || r.Header.Get("Idempotency-Key") != "idem" {
				t.Error("bad grant request")
			}
			if f.mutate != nil {
				f.mutate()
			}
			f.grants++
			if f.grants <= f.busyGrants {
				refuse(w)
				return
			}
			ref := f.ref
			no := false
			ref.SHA256Verified = &no
			ref.Integrity = &blobwire.Integrity{Algorithm: "sha256", Value: abcSHA}
			sum, _ := hex.DecodeString(abcSHA)
			json.NewEncoder(w).Encode(blobwire.UploadGrant{Ref: ref, Upload: blobwire.Request{Method: "PUT", URL: f.direct.URL + "/object?private=signature", ExpiresAt: f.now.Add(5 * time.Minute).Format(time.RFC3339), Headers: map[string]string{"Content-Length": "3", "Content-Type": "application/octet-stream", "Content-Disposition": "attachment", "Cache-Control": "private, no-store", "If-None-Match": "*", "x-amz-checksum-sha256": base64.StdEncoding.EncodeToString(sum), "x-amz-meta-vecnet-checksum-profile": "sha256", "x-amz-meta-vecnet-checksum": base64.StdEncoding.EncodeToString(sum)}}, CompleteURL: "/v1/blobs/uploads/" + testID + "/complete"})
		case strings.HasSuffix(r.URL.Path, "/complete"):
			f.completes++
			if f.completes <= f.busy {
				refuse(w)
				return
			}
			ref := f.ref
			if f.completion != nil {
				ref = *f.completion
			}
			// Ref.MarshalJSON rejects some deliberately malformed completion
			// fixtures. Send their fields unchanged to exercise client validation.
			type rawRef blobwire.Ref
			if err := json.NewEncoder(w).Encode(rawRef(ref)); err != nil {
				t.Errorf("encode completion fixture: %v", err)
			}
		default:
			f.mints++
			if f.hubCode != "" {
				w.Header().Set("Retry-After", "17")
				w.WriteHeader(410)
				json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": f.hubCode, "message": "private=signature", "details": map[string]any{"retry_after_seconds": 17}}})
				return
			}
			if r.URL.Query().Get("blob_id") != testID {
				t.Error("missing stable ID")
			}
			g := f.grant
			if g.SHA256 == "" {
				token := strconv.Itoa(f.mints)
				f.capabilities[token] = f.now.Add(600 * time.Second)
				g = blobwire.DownloadGrant{BlobID: testID, SHA256: abcSHA, SHA256Verified: f.ref.SHA256Verified, Integrity: f.ref.Integrity, Size: 3, MediaType: "text/plain", RetentionClass: "keep", Method: "GET", URL: f.direct.URL + "/object?capability=" + token, ExpiresAt: f.now.Add(600 * time.Second).Format(time.RFC3339)}
			}
			// Bypass the wire marshaler so malformed metadata reaches the client.
			type rawGrant blobwire.DownloadGrant
			json.NewEncoder(w).Encode(rawGrant(g))
		}
	}))
	t.Cleanup(hub.Close)
	auth := transportFunc(func(r *http.Request) (*http.Response, error) {
		r.Header.Set("Authorization", "Bearer fake-hub")
		r.Header.Set("Cookie", "hub-only=1")
		return http.DefaultTransport.RoundTrip(r)
	})
	f.client = New(hub.URL, auth, nil, nil)
	f.client.Now = func() time.Time { return f.now }
	return f
}
func TestR2UploadUsingSkipsSecondDiscovery(t *testing.T) {
	f := newFixture(t)
	caps, err := f.client.Discover(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	seen := f.discovers
	ref, err := f.client.UploadUsing(context.Background(), caps, strings.NewReader("abc"), 3, "text/plain", "idem")
	if err != nil || ref.BlobID != testID || f.discovers != seen || f.puts != 1 || f.completes != 1 {
		t.Fatalf("upload using snapshot failed or rediscovered: %v discovers=%d", err, f.discovers)
	}
}

func TestUploadUsingRejectsUnknownBackend(t *testing.T) {
	f := newFixture(t)
	_, err := f.client.UploadUsing(context.Background(), Capabilities{Backend: "other", MaxSize: MaxSize}, strings.NewReader("abc"), 3, "text/plain", "idem")
	var transferErr *Error
	if !errors.As(err, &transferErr) || transferErr.Code != "bad_response" || f.puts != 0 || f.completes != 0 || f.discovers != 0 {
		t.Fatal("unknown backend reached a transfer or rediscovered")
	}
}

func TestR2UploadTransport(t *testing.T) {
	f := newFixture(t)
	ref, err := f.client.Upload(context.Background(), strings.NewReader("abc"), 3, "text/plain", "idem")
	if err != nil || ref.BlobID != testID || ref.Integrity == nil || !ref.Integrity.Verified || f.puts != 1 || f.completes != 1 {
		t.Fatalf("upload failed: %v, puts=%d completes=%d", err, f.puts, f.completes)
	}
}

// waitBySteppingClock makes each wait between completions move f.now instead of
// taking time, and returns the waits.
func (f *fixture) waitBySteppingClock(t *testing.T) *[]time.Duration {
	t.Helper()
	var waits []time.Duration
	old := completionWait
	completionWait = func(ctx context.Context, d time.Duration) error {
		waits = append(waits, d)
		f.now = f.now.Add(d)
		return ctx.Err()
	}
	t.Cleanup(func() { completionWait = old })
	return &waits
}

// The object is stored and its grant is paid for by then: a new upload would
// send the bytes again and use up the daily quota twice.
func TestR2UploadRetriesBusyCompletion(t *testing.T) {
	for _, tc := range []struct {
		name            string
		busy, hint      int
		wantErr         string
		completes       int
		each, totalWait time.Duration
	}{
		{"no hint", 2, 0, "", 3, time.Second, 2 * time.Second},
		{"hint", 2, 7, "", 3, 7 * time.Second, 14 * time.Second},
		// The grant lasts 300 s; a try at its end would only be told so.
		{"never free", 1 << 30, 100, "upload_busy", 3, 100 * time.Second, 200 * time.Second},
		{"hint past the grant", 1 << 30, 300, "upload_busy", 1, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.busy, f.retryAfter = tc.busy, tc.hint
			waits := f.waitBySteppingClock(t)
			ref, err := f.client.Upload(context.Background(), strings.NewReader("abc"), 3, "text/plain", "idem")
			if tc.wantErr == "" {
				if err != nil || ref.BlobID != testID {
					t.Fatalf("upload = %+v, %v; want the reference", ref, err)
				}
			} else if e := (*Error)(nil); !errors.As(err, &e) || e.Code != tc.wantErr || e.RetryAfterSeconds != tc.hint {
				t.Fatalf("err = %v, want %s with the hub's hint", err, tc.wantErr)
			}
			if f.completes != tc.completes || f.grants != 1 || f.puts != 1 {
				t.Fatalf("completes=%d grants=%d puts=%d, want %d, 1 and 1", f.completes, f.grants, f.puts, tc.completes)
			}
			var total time.Duration
			for _, d := range *waits {
				if total += d; d != tc.each {
					t.Errorf("waited %s, want %s", d, tc.each)
				}
			}
			if total != tc.totalWait {
				t.Errorf("waited %s in all, want %s", total, tc.totalWait)
			}
		})
	}
}

func TestR2UploadRetriesNothingElse(t *testing.T) {
	// upload_busy for a grant means 20 open grants, which can take 5 minutes.
	f := newFixture(t)
	f.busyGrants, f.retryAfter = 1<<30, 1
	waits := f.waitBySteppingClock(t)
	var e *Error
	if _, err := f.client.Upload(context.Background(), strings.NewReader("abc"), 3, "text/plain", "idem"); !errors.As(err, &e) || e.Code != "upload_busy" {
		t.Fatalf("err = %v, want upload_busy", err)
	}
	if f.grants != 1 || f.puts != 0 || len(*waits) != 0 {
		t.Fatalf("grants=%d puts=%d waits=%v, want one grant request and no wait", f.grants, f.puts, *waits)
	}

	f = newFixture(t)
	f.busy, f.retryAfter, f.busyCode = 1<<30, 1, "rate_limited"
	waits = f.waitBySteppingClock(t)
	if _, err := f.client.Upload(context.Background(), strings.NewReader("abc"), 3, "text/plain", "idem"); !errors.As(err, &e) || e.Code != "rate_limited" {
		t.Fatalf("err = %v, want rate_limited", err)
	}
	if f.completes != 1 || len(*waits) != 0 {
		t.Fatalf("completes=%d waits=%v, want one and none", f.completes, *waits)
	}
}

func TestR2UploadBusyWaitEndsWithContext(t *testing.T) {
	f := newFixture(t)
	f.busy, f.retryAfter = 1<<30, 200
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	old := completionWait
	t.Cleanup(func() { completionWait = old })
	completionWait = func(ctx context.Context, d time.Duration) error {
		cancel()
		return old(ctx, d)
	}
	if _, err := f.client.Upload(ctx, strings.NewReader("abc"), 3, "text/plain", "idem"); !errors.Is(err, context.Canceled) || f.completes != 1 {
		t.Fatalf("err = %v after %d completions, want canceled after 1", err, f.completes)
	}
}
func TestR2UploadRedirectAndMutation(t *testing.T) {
	for _, kind := range []string{"redirect", "changed", "cancel"} {
		t.Run(kind, func(t *testing.T) {
			f := newFixture(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			r := bytes.NewReader([]byte("abc"))
			switch kind {
			case "redirect":
				f.putStatus = 307
			case "changed":
				f.mutate = func() { r.Reset([]byte("xyz")) }
			case "cancel":
				f.mutate = cancel
			}
			_, err := f.client.Upload(ctx, r, 3, "text/plain", "idem")
			if err == nil || f.completes != 0 || f.redirects != 0 {
				t.Fatalf("unsafe completion: err=%v completes=%d redirects=%d", err, f.completes, f.redirects)
			}
		})
	}
}
func TestR2DownloadRepeatableAndBounded(t *testing.T) {
	f := newFixture(t)
	var previous string
	start := f.now
	for i := 0; i < 3; i++ {
		f.now = start.Add(time.Duration(i) * 601 * time.Second)
		if previous != "" {
			resp, err := http.Get(previous)
			if err != nil {
				t.Fatal("expired capability probe failed")
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusForbidden {
				t.Fatal("expired capability remained usable")
			}
		}
		b, g, err := f.client.Download(context.Background(), abcSHA, testID, 3)
		if err != nil || string(b) != "abc" || g.BlobID != testID {
			t.Fatalf("download %d: %v", i, err)
		}
		if g.URL == previous {
			t.Fatal("mint reused previous capability")
		}
		previous = g.URL
	}
	if f.mints != 3 || f.discovers != 3 || !reflect.DeepEqual(f.accepted, []int{1, 2, 3}) {
		t.Fatalf("fresh exchanges=%d discovery=%d", f.mints, f.discovers)
	}
	for _, body := range []string{"abcd", "xyz", "ab"} {
		f.body = body
		b, _, err := f.client.Download(context.Background(), abcSHA, testID, 3)
		if err == nil || b != nil {
			t.Fatal("bad full object accepted")
		}
	}
	f.body = "abc"
	f.getStatus = 206
	if _, _, err := f.client.Download(context.Background(), abcSHA, testID, 3); err == nil {
		t.Fatal("range claimed full digest")
	}
	f.getStatus = 307
	if _, _, err := f.client.Download(context.Background(), abcSHA, testID, 3); err == nil || f.redirects != 0 {
		t.Fatal("followed redirect")
	}
}
func TestR2DownloadStateAndRetry(t *testing.T) {
	for _, code := range []string{"blob_expired", "blob_purged", "blob_url_rate_limited"} {
		t.Run(code, func(t *testing.T) {
			f := newFixture(t)
			f.hubCode = code
			b, g, err := f.client.Download(context.Background(), abcSHA, testID, 3)
			var e *Error
			if !errors.As(err, &e) || e.Code != code || e.RetryAfterSeconds != 17 || b != nil || g.URL != "" || strings.Contains(err.Error(), "signature") || f.mints != 1 {
				t.Fatal("state/retry contract lost")
			}
		})
	}
}
func TestR2DownloadRejectsUntrustedGrant(t *testing.T) {
	for _, kind := range []string{"valid", "origin", "deadline", "too-long", "unverified", "integrity-unverified", "integrity-algorithm", "integrity-digest", "identity", "hash", "method", "size", "object-expiry"} {
		t.Run(kind, func(t *testing.T) {
			f := newFixture(t)
			// This registered capability remains usable even when grant metadata
			// is invalid. Only the validation under test can prevent the GET.
			f.capabilities["valid"] = f.now.Add(600 * time.Second)
			g := blobwire.DownloadGrant{BlobID: testID, SHA256: abcSHA, SHA256Verified: f.ref.SHA256Verified, Integrity: f.ref.Integrity, Size: 3, Method: "GET", RetentionClass: "keep", URL: f.direct.URL + "/object?capability=valid", ExpiresAt: f.now.Add(600 * time.Second).Format(time.RFC3339)}
			// A reachable second origin avoids DNS/external-network errors masking
			// a missing origin guard and also returns otherwise valid bytes.
			otherGets := 0
			other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				otherGets++
				io.WriteString(w, "abc")
			}))
			defer other.Close()
			want := "bad_response"
			switch kind {
			case "valid":
			case "origin":
				g.URL = other.URL + "/object?capability=valid"
			case "deadline":
				g.ExpiresAt = f.now.Format(time.RFC3339)
				want = "blob_capability_expired"
			case "too-long":
				// Past the small clock-skew budget. A client one second behind a
				// legal 600s grant is covered by TestR2MaxTTLSurvivesClientClockLag.
				g.ExpiresAt = f.now.Add(603 * time.Second).Format(time.RFC3339)
				want = "blob_capability_expired"
			case "unverified":
				no := false
				g.SHA256Verified = &no
			case "integrity-unverified":
				i := *g.Integrity
				i.Verified = false
				g.Integrity = &i
			case "integrity-algorithm":
				i := *g.Integrity
				i.Algorithm = "unknown"
				g.Integrity = &i
			case "integrity-digest":
				i := *g.Integrity
				i.Value = strings.Repeat("a", 64)
				g.Integrity = &i
			case "identity":
				g.BlobID = "blo_00000000000000000000000002"
			case "hash":
				g.SHA256 = strings.Repeat("a", 64)
			case "method":
				g.Method = "PUT"
			case "size":
				g.Size = 4
			case "object-expiry":
				at := f.now.Add(time.Minute).Format(time.RFC3339)
				g.ObjectExpiresAt = &at
			}
			f.grant = g
			b, got, err := f.client.Download(context.Background(), abcSHA, testID, 3)
			if kind == "valid" {
				if err != nil || string(b) != "abc" || got.BlobID != testID || f.gets != 1 || otherGets != 0 {
					t.Fatal("valid control capability failed")
				}
				return
			}
			var e *Error
			if !errors.As(err, &e) || e.Status != 0 || e.Code != want || b != nil || got.URL != "" {
				t.Errorf("grant did not return typed validation reason %s", want)
			}
			if f.gets != 0 || otherGets != 0 {
				t.Errorf("untrusted grant reached a direct endpoint: allowed=%d other=%d", f.gets, otherGets)
			}
		})
	}
}
func TestR2MaxTTLSurvivesClientClockLag(t *testing.T) {
	issued := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	lag := time.Second
	t.Run("upload", func(t *testing.T) {
		f := newFixture(t)
		f.now = issued
		f.client.Now = func() time.Time { return issued.Add(-lag) }
		ref, err := f.client.Upload(context.Background(), strings.NewReader("abc"), 3, "text/plain", "idem")
		if err != nil || ref.BlobID != testID || f.puts != 1 || f.completes != 1 {
			t.Fatalf("1s-behind client abandoned a 5-minute grant: err=%v puts=%d completes=%d", err, f.puts, f.completes)
		}
	})
	t.Run("download", func(t *testing.T) {
		f := newFixture(t)
		f.now = issued
		f.client.Now = func() time.Time { return issued.Add(-lag) }
		b, g, err := f.client.Download(context.Background(), abcSHA, testID, 3)
		if err != nil || string(b) != "abc" || g.URL == "" || f.gets != 1 || f.mints != 1 {
			t.Fatalf("1s-behind client refused a 10-minute grant: err=%v gets=%d mints=%d", err, f.gets, f.mints)
		}
	})
	t.Run("upload-beyond-budget", func(t *testing.T) {
		f := newFixture(t)
		f.now = issued
		f.client.Now = func() time.Time { return issued.Add(-3 * time.Second) }
		_, err := f.client.Upload(context.Background(), strings.NewReader("abc"), 3, "text/plain", "idem")
		var e *Error
		if !errors.As(err, &e) || e.Code != "blob_capability_expired" || f.puts != 0 || f.completes != 0 {
			t.Fatalf("grant more than 2s past the PUT cap was used: err=%v puts=%d completes=%d", err, f.puts, f.completes)
		}
	})
}

func TestR2DownloadExpiredCapabilityRefreshIsBounded(t *testing.T) {
	f := newFixture(t)
	f.getStatus = 403
	_, g, err := f.client.Download(context.Background(), abcSHA, testID, 3)
	if err == nil || g.URL != "" || f.mints != 2 {
		t.Fatalf("unbounded or missing refresh: mints=%d", f.mints)
	}
}

func TestR2DownloadRefreshSucceeds(t *testing.T) {
	f := newFixture(t)
	calls := 0
	var first string
	f.client.transfer.Transport = transportFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			first = r.URL.String()
			f.now = f.now.Add(601 * time.Second)
		} else if r.URL.String() == first {
			t.Error("refresh reused expired capability")
		}
		return http.DefaultTransport.RoundTrip(r)
	})
	b, _, err := f.client.Download(context.Background(), abcSHA, testID, 3)
	if err != nil || string(b) != "abc" || f.mints != 2 || calls != 2 || !reflect.DeepEqual(f.accepted, []int{2}) {
		t.Fatalf("bounded fresh exchange failed: %v", err)
	}
}
func TestR2DownloadRemintsOnlyExpiredCapability(t *testing.T) {
	t.Run("expired-then-fresh", func(t *testing.T) {
		f := newFixture(t)
		f.grant = r2Grant(f, f.now.Format(time.RFC3339), "")
		original := f.client.hub.Transport
		f.client.hub.Transport = transportFunc(func(r *http.Request) (*http.Response, error) {
			resp, err := original.RoundTrip(r)
			if strings.HasSuffix(r.URL.Path, "/download") && f.mints == 1 {
				f.grant = blobwire.DownloadGrant{}
			}
			return resp, err
		})
		b, _, err := f.client.Download(context.Background(), abcSHA, testID, 3)
		if err != nil || string(b) != "abc" || f.mints != 2 || f.gets != 1 {
			t.Fatalf("expired capability did not refresh once: err=%v mints=%d gets=%d", err, f.mints, f.gets)
		}
	})
	t.Run("expired-stays-expired", func(t *testing.T) {
		f := newFixture(t)
		f.grant = r2Grant(f, f.now.Format(time.RFC3339), "")
		_, _, err := f.client.Download(context.Background(), abcSHA, testID, 3)
		var e *Error
		if !errors.As(err, &e) || e.Code != "blob_capability_expired" || f.mints != 2 || f.gets != 0 {
			t.Fatalf("second expired capability = %v mints=%d gets=%d", err, f.mints, f.gets)
		}
	})
	for _, kind := range []string{"origin", "too-long", "past-object", "object-already-ended"} {
		t.Run(kind, func(t *testing.T) {
			f := newFixture(t)
			otherGets := 0
			other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				otherGets++
				io.WriteString(w, "abc")
			}))
			defer other.Close()
			want := "bad_response"
			g := r2Grant(f, f.now.Add(600*time.Second).Format(time.RFC3339), "")
			switch kind {
			case "origin":
				g.URL = other.URL + "/object"
			case "too-long":
				g.ExpiresAt = f.now.Add(603 * time.Second).Format(time.RFC3339)
				want = "blob_capability_expired"
			case "past-object":
				at := f.now.Add(time.Minute).Format(time.RFC3339)
				g.ObjectExpiresAt = &at
			case "object-already-ended":
				at := f.now.Format(time.RFC3339)
				g.ObjectExpiresAt = &at
			}
			f.grant = g
			b, got, err := f.client.Download(context.Background(), abcSHA, testID, 3)
			var e *Error
			if !errors.As(err, &e) || e.Code != want || b != nil || got.URL != "" || f.mints != 1 || f.gets != 0 || otherGets != 0 {
				t.Fatalf("%s minted again or fetched: err=%v mints=%d gets=%d other=%d", kind, err, f.mints, f.gets, otherGets)
			}
		})
	}
}

func r2Grant(f *fixture, deadline, local string) blobwire.DownloadGrant {
	return blobwire.DownloadGrant{
		BlobID: testID, SHA256: abcSHA, SHA256Verified: f.ref.SHA256Verified, Integrity: f.ref.Integrity,
		Size: 3, Method: "GET", RetentionClass: "keep", LocalPath: local,
		URL: f.direct.URL + "/object?capability=held", ExpiresAt: deadline,
	}
}

func TestR2UploadEmptyOrNegativeSize(t *testing.T) {
	f := newFixture(t)
	posts := 0
	original := f.client.hub.Transport
	f.client.hub.Transport = transportFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/v1/blobs/uploads" {
			posts++
		}
		return original.RoundTrip(r)
	})
	for _, size := range []int64{0, -1} {
		_, err := f.client.Upload(context.Background(), strings.NewReader("abc"), size, "text/plain", "idem")
		var e *Error
		if !errors.As(err, &e) || e.Code != "invalid_value" {
			t.Fatalf("size %d = %v, want invalid_value", size, err)
		}
	}
	_, err := f.client.Upload(context.Background(), strings.NewReader("abc"), MaxSize+1, "text/plain", "idem")
	var e *Error
	if !errors.As(err, &e) || e.Code != "payload_too_large" {
		t.Fatalf("oversize = %v, want payload_too_large", err)
	}
	if posts != 0 || f.puts != 0 {
		t.Fatalf("invalid size reached the hub or provider: posts=%d puts=%d", posts, f.puts)
	}
}

func TestR2HubLocalDownloads(t *testing.T) {
	for _, tc := range []struct {
		name, body, media string
	}{
		{name: "grandfathered-disk", body: "old attachment", media: "application/octet-stream"},
		{name: "durable-text", body: strings.Repeat("durable message text\n", 100), media: "text/plain; charset=utf-8"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sum := sha256.Sum256([]byte(tc.body))
			sha := hex.EncodeToString(sum[:])
			path := "/v1/blobs/" + sha
			mints, gets := 0, 0
			hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer fake-hub" {
					t.Error("local grant and bytes require hub authentication")
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				switch r.URL.Path {
				case "/v1/blob-capabilities":
					json.NewEncoder(w).Encode(Capabilities{Backend: "r2", MaxSize: MaxSize, ChecksumProfile: "sha256"})
				case path + "/download":
					mints++
					if r.URL.Query().Get("blob_id") != "" {
						t.Error("local reference acquired an R2 blob id")
					}
					json.NewEncoder(w).Encode(blobwire.DownloadGrant{LocalPath: path, SHA256: sha, Size: int64(len(tc.body)), MediaType: tc.media})
				case path:
					gets++
					w.Header().Set("Content-Type", tc.media)
					io.WriteString(w, tc.body)
				default:
					t.Error("unexpected hub path")
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer hub.Close()
			auth := transportFunc(func(r *http.Request) (*http.Response, error) {
				r.Header.Set("Authorization", "Bearer fake-hub")
				return http.DefaultTransport.RoundTrip(r)
			})
			direct := transportFunc(func(*http.Request) (*http.Response, error) {
				t.Error("local download reached provider transport")
				return nil, errors.New("unexpected provider request")
			})
			client := New(hub.URL, auth, direct, nil)
			b, grant, err := client.Download(context.Background(), sha, "", MaxSize)
			if err != nil || string(b) != tc.body || grant.LocalPath != path || grant.SHA256 != sha || grant.Size != int64(len(tc.body)) || grant.MediaType != tc.media || grant.URL != "" || mints != 1 || gets != 1 {
				t.Fatalf("R2 hub local download failed: err=%v mints=%d gets=%d", err, mints, gets)
			}
		})
	}
}

func TestR2CapabilitySnapshotRejectsHubBodyGrant(t *testing.T) {
	for _, tc := range []struct {
		name, id, blobID, local string
		sha, directURL          string
	}{
		{name: "local-path-with-blob-id", id: testID, blobID: testID, local: "/v1/blobs/" + abcSHA},
		{name: "local-path-for-requested-blob-id", id: testID, local: "/v1/blobs/" + abcSHA},
		{name: "local-path-with-unrequested-blob-id", blobID: testID, local: "/v1/blobs/" + abcSHA},
		{name: "local-path-wrong-hash", local: "/v1/blobs/" + strings.Repeat("0", 64)},
		{name: "local-grant-wrong-hash", local: "/v1/blobs/" + abcSHA, sha: strings.Repeat("0", 64)},
		{name: "local-grant-with-url", local: "/v1/blobs/" + abcSHA, directURL: "https://untrusted.invalid/object?signature=canary"},
		{name: "empty-blob-id-without-flag"},
		{name: "empty-blob-id-with-flag", id: testID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			bodyGets := 0
			original := f.client.hub.Transport
			grant := r2Grant(f, f.now.Add(600*time.Second).Format(time.RFC3339), tc.local)
			grant.BlobID = tc.blobID
			if tc.local != "" {
				grant.URL = tc.directURL
			}
			if tc.sha != "" {
				grant.SHA256 = tc.sha
			}
			f.client.hub.Transport = transportFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/v1/blobs/"+abcSHA+"/download" {
					f.mints++
					var buf bytes.Buffer
					type rawGrant blobwire.DownloadGrant
					json.NewEncoder(&buf).Encode(rawGrant(grant))
					return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(&buf), ContentLength: int64(buf.Len())}, nil
				}
				if r.URL.Path == "/v1/blobs/"+abcSHA {
					bodyGets++
					return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("abc")), ContentLength: 3}, nil
				}
				return original.RoundTrip(r)
			})
			b, got, err := f.client.Download(context.Background(), abcSHA, tc.id, 3)
			var e *Error
			if !errors.As(err, &e) || e.Code != "bad_response" || b != nil || got.URL != "" || bodyGets != 0 || f.gets != 0 || f.mints != 1 {
				t.Fatalf("hub-body grant accepted: err=%v bodyGets=%d gets=%d mints=%d", err, bodyGets, f.gets, f.mints)
			}
		})
	}
}

func TestR2DownloadChecksTransferRequestError(t *testing.T) {
	f := newFixture(t)
	prev := newTransferRequest
	t.Cleanup(func() { newTransferRequest = prev })
	newTransferRequest = func(context.Context, string, string, io.Reader) (*http.Request, error) {
		return nil, errors.New("rejected request")
	}
	b, g, err := f.client.Download(context.Background(), abcSHA, testID, 3)
	var e *Error
	if !errors.As(err, &e) || e.Code != "bad_response" || b != nil || g.URL != "" || f.gets != 0 || f.mints != 1 {
		t.Fatalf("transfer request error = %v gets=%d mints=%d", err, f.gets, f.mints)
	}
}

func TestR2UploadCapsAndProgress(t *testing.T) {
	f := newFixture(t)
	var progress []int64
	f.client.Progress = func(n int64) { progress = append(progress, n) }
	if _, err := f.client.Upload(context.Background(), strings.NewReader("abc"), 3, "text/plain", "idem"); err != nil {
		t.Fatal(err)
	}
	if len(progress) == 0 || progress[len(progress)-1] != 3 {
		t.Fatal("missing transfer progress")
	}
	for _, n := range progress {
		if n > 3 {
			t.Fatal("digest pass counted as PUT bytes")
		}
	}
	for _, size := range []int64{-1, 0, MaxSize + 1} {
		if _, err := f.client.Upload(context.Background(), strings.NewReader("abc"), size, "text/plain", "idem"); err == nil {
			t.Fatal("upload bound accepted")
		}
	}
	if f.puts != 1 {
		t.Fatal("out-of-bounds upload reached provider")
	}
}

func TestR2UploadRejectsInvalidCompletion(t *testing.T) {
	for _, kind := range []string{"missing-verification", "false-verification", "missing-integrity", "unverified-integrity", "integrity-algorithm", "integrity-digest", "identity", "size", "digest"} {
		t.Run(kind, func(t *testing.T) {
			f := newFixture(t)
			ref := f.ref
			integrity := *ref.Integrity
			ref.Integrity = &integrity
			switch kind {
			case "missing-verification":
				ref.SHA256Verified = nil
			case "false-verification":
				no := false
				ref.SHA256Verified = &no
			case "missing-integrity":
				ref.Integrity = nil
			case "unverified-integrity":
				ref.Integrity.Verified = false
			case "integrity-algorithm":
				ref.Integrity.Algorithm = "unknown"
			case "integrity-digest":
				ref.Integrity.Value = strings.Repeat("0", 64)
			case "identity":
				ref.BlobID = "blo_00000000000000000000000002"
			case "size":
				ref.Size = 4
			case "digest":
				ref.SHA256 = strings.Repeat("0", 64)
			}
			f.completion = &ref
			got, err := f.client.Upload(context.Background(), strings.NewReader("abc"), 3, "text/plain", "idem")
			var e *Error
			if !errors.As(err, &e) || e.Code != "bad_response" || !reflect.DeepEqual(got, blobwire.Ref{}) || f.puts != 1 || f.completes != 1 {
				t.Fatal("invalid completion must fail after PUT and completion with an empty reference")
			}
		})
	}
}

// net/http makes one HTTP/2 DATA frame of each read, and a PING waits for it.
func TestUploadBodiesAreReadInSmallPieces(t *testing.T) {
	data := bytes.Repeat([]byte("0123456789abcdef!"), 6000)
	sum := sha256.Sum256(data)
	digest, checksum := hex.EncodeToString(sum[:]), base64.StdEncoding.EncodeToString(sum[:])
	size := int64(len(data))
	const origin = "https://objects.example"
	for _, backend := range []string{"disk", "r2"} {
		t.Run(backend, func(t *testing.T) {
			answer := func(v any) (*http.Response, error) {
				b, err := json.Marshal(v)
				return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(b))}, err
			}
			verified, puts := true, 0
			ref := blobwire.Ref{SHA256: digest, Size: size}
			if backend == "r2" {
				ref = blobwire.Ref{BlobID: testID, SHA256: digest, SHA256Verified: &verified, Integrity: &blobwire.Integrity{Algorithm: "sha256", Value: digest, Verified: true}, Size: size, RetentionClass: "keep"}
			}
			put := func(r *http.Request) (*http.Response, error) {
				puts++
				if r.ContentLength != size {
					t.Errorf("Content-Length %d, want %d", r.ContentLength, size)
				}
				var got []byte
				for buf := make([]byte, 512<<10); ; {
					n, err := r.Body.Read(buf)
					if n > 16<<10 {
						t.Fatalf("one read returned %d bytes", n)
					}
					got = append(got, buf[:n]...)
					if err == io.EOF {
						break
					} else if err != nil {
						t.Fatal(err)
					}
				}
				if !bytes.Equal(got, data) {
					t.Errorf("the body changed: %d bytes, want %d", len(got), size)
				}
				return answer(ref)
			}
			hub := transportFunc(func(r *http.Request) (*http.Response, error) {
				switch {
				case r.URL.Path == "/v1/blob-capabilities":
					return answer(map[string]any{"backend": backend, "max_size": MaxSize, "checksum_profile": "sha256", "download_origins": []string{origin}})
				case r.URL.Path == "/v1/blobs/uploads":
					return answer(blobwire.UploadGrant{Ref: ref, Upload: blobwire.Request{Method: "PUT", URL: origin + "/object", ExpiresAt: time.Now().Add(4 * time.Minute).Format(time.RFC3339), Headers: map[string]string{"Content-Length": strconv.FormatInt(size, 10), "Content-Type": "application/octet-stream", "Content-Disposition": "attachment", "Cache-Control": "private, no-store", "If-None-Match": "*", "x-amz-checksum-sha256": checksum, "x-amz-meta-vecnet-checksum-profile": "sha256", "x-amz-meta-vecnet-checksum": checksum}}})
				case strings.HasSuffix(r.URL.Path, "/complete"):
					return answer(ref)
				}
				return put(r)
			})
			client := New("https://hub.example", hub, transportFunc(put), nil)
			var progress int64
			client.Progress = func(n int64) { progress = n }
			got, err := client.Upload(context.Background(), bytes.NewReader(data), size, "text/plain", "idem")
			if err != nil || got.SHA256 != digest || puts != 1 {
				t.Fatalf("upload = %+v, %v after %d PUTs", got, err, puts)
			}
			if backend == "r2" && progress != size {
				t.Errorf("progress ended at %d of %d", progress, size)
			}
		})
	}
}
