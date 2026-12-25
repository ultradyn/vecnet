package hub_test

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/auth"
	"github.com/XertroV/vecnet/internal/hub"
	"github.com/XertroV/vecnet/internal/testhub"
)

func TestAvatarR2DurableContentUnchanged(t *testing.T) {
	env := testhub.Start(t)
	enableR2Durable(t, env)
	input := r2AvatarPNG(t)
	sha, err := env.Hub.AdminSetAvatar(context.Background(), env.OperatorPeer, input)
	if err != nil {
		t.Fatal(err)
	}
	caller := auth.Caller{Kind: "operator", PeerID: env.OperatorPeer}
	before, _, err := env.Hub.Avatar(context.Background(), caller, env.OperatorPeer)
	if err != nil {
		t.Fatal(err)
	}
	env.Now.Advance(48 * time.Hour)
	if err := env.Hub.Blobs.Transfers.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	after, afterSHA, err := env.Hub.Avatar(context.Background(), caller, env.OperatorPeer)
	if err != nil || sha != afterSHA || !bytes.Equal(before, after) {
		t.Fatal("attachment cleanup changed avatar PNG")
	}
}

// Security: an upload keeps its place until its image is set, so whole bodies
// that wait for a decode are limited like the ones still being sent.
func TestAvatarBodiesWaitingForDecode(t *testing.T) {
	patient, quick := testhub.Start(t), testhub.Start(t) // they share the process's places
	patient.Hub.AvatarWait, quick.Hub.AvatarWait = time.Minute, 20*time.Millisecond
	_, quickSec := quick.NewPeer("session", "Q")
	release, err := hub.HoldAvatarDecodes()
	if err != nil {
		t.Fatal(err)
	}
	release = sync.OnceFunc(release)
	t.Cleanup(release) // a failure here must not hang the hub's shutdown

	img := r2AvatarPNG(t)
	put := func(env *testhub.Env, secret string, body []byte) (int, string) {
		req, err := http.NewRequest(http.MethodPut, env.URL+"/v1/peers/me/avatar", bytes.NewReader(body))
		if err != nil {
			return 0, err.Error()
		}
		req.Header.Set("Authorization", "Bearer "+secret)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return 0, err.Error()
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(raw)
	}
	status := make(chan int, hub.MaxAvatarImages)
	for i := range hub.MaxAvatarImages / hub.MaxAvatarImagesPerCaller {
		_, secret := patient.NewPeer("session", fmt.Sprintf("P%d", i))
		for range hub.MaxAvatarImagesPerCaller {
			go func() {
				code, _ := put(patient, secret, img)
				status <- code
			}()
		}
	}
	// What is no image is refused before it needs a decode, so a 429 for it can
	// only mean that no place for a body is free.
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(time.Millisecond) {
		code, body := put(quick, quickSec, []byte("no image"))
		if code == http.StatusTooManyRequests && strings.Contains(body, `"avatar_busy"`) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("an upload beside %d bodies that wait for a decode = %d %s; want 429 avatar_busy", hub.MaxAvatarImages, code, body)
		}
	}
	release()
	for range hub.MaxAvatarImages {
		if code := <-status; code != http.StatusOK {
			t.Errorf("an upload that waited for its decode = %d, want 200", code)
		}
	}
}

// Security: the same for an image the hub fetched. It has as many bytes in memory
// as an uploaded one until its decode.
func TestFetchedAvatarsWaitingForDecode(t *testing.T) {
	patient, quick := testhub.Start(t), testhub.Start(t) // they share the process's places
	patient.Hub.AvatarWait, quick.Hub.AvatarWait = time.Minute, 100*time.Millisecond
	_, quickSec := quick.NewPeer("session", "Q")
	release, err := hub.HoldAvatarDecodes()
	if err != nil {
		t.Fatal(err)
	}
	release = sync.OnceFunc(release)
	t.Cleanup(release) // a failure here must not hang the hub's shutdown

	img := r2AvatarPNG(t)
	fetched := make(chan struct{}, hub.MaxAvatarImages)
	patient.Hub.AvatarClient = &http.Client{Transport: t2RoundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, ContentLength: int64(len(img)),
			Body: closeSignal{bytes.NewReader(img), fetched}, Request: r}, nil
	})}
	put := func(env *testhub.Env, secret, ctype, body string) (int, string) {
		req, err := http.NewRequest(http.MethodPut, env.URL+"/v1/peers/me/avatar", strings.NewReader(body))
		if err != nil {
			return 0, err.Error()
		}
		req.Header.Set("Authorization", "Bearer "+secret)
		req.Header.Set("Content-Type", ctype)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return 0, err.Error()
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(raw)
	}
	status := make(chan int, hub.MaxAvatarImages)
	for i := range hub.MaxAvatarImages / hub.MaxAvatarImagesPerCaller {
		_, secret := patient.NewPeer("session", fmt.Sprintf("P%d", i))
		for range hub.MaxAvatarImagesPerCaller {
			go func() {
				code, _ := put(patient, secret, "application/json", `{"url": "https://example.com/a.png"}`)
				status <- code
			}()
		}
	}
	for i := range hub.MaxAvatarImages {
		select {
		case <-fetched:
		case <-time.After(30 * time.Second):
			t.Fatalf("%d fetches ended, want %d", i, hub.MaxAvatarImages)
		}
	}
	code, body := put(quick, quickSec, "image/png", "no image")
	if code != http.StatusTooManyRequests || !strings.Contains(body, `"avatar_busy"`) {
		t.Errorf("an upload beside %d fetched images that wait for a decode = %d %s; want 429 avatar_busy", hub.MaxAvatarImages, code, body)
	}
	release()
	for range hub.MaxAvatarImages {
		if code := <-status; code != http.StatusOK {
			t.Errorf("a fetched image that waited for its decode = %d, want 200", code)
		}
	}
}

// closeSignal is a response body that reports its Close.
type closeSignal struct {
	io.Reader
	closed chan<- struct{}
}

func (c closeSignal) Close() error {
	c.closed <- struct{}{}
	return nil
}

func r2AvatarPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.NRGBA{R: 255, A: 255})
	var input bytes.Buffer
	if err := png.Encode(&input, img); err != nil {
		t.Fatal(err)
	}
	return input.Bytes()
}
