package hub

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/png"
	"net/http"
	"os"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/auth"
)

// Security: a large decode runs alone. Small ones used to run beside it, and
// what they left on the heap could take a 512 MB hub over its limit.
func TestAvatarDecodeSlots(t *testing.T) {
	gone, cancel := context.WithCancel(context.Background())
	cancel() // a caller that cannot wait: it gets no slot unless one is free
	const large, small = int64(smallAvatarDecode + 1), int64(smallAvatarDecode)
	take := func(need int64) func() {
		t.Helper()
		release, err := avatarDecodeSlot(context.Background(), need)
		if err != nil {
			t.Fatal(err)
		}
		release = sync.OnceFunc(release)
		t.Cleanup(release) // a failure here must not hang the tests after it
		return release
	}
	waits := func(what string, need int64) {
		t.Helper()
		// The loop is because select may notice the cancelled context first.
		for range 50 {
			release, err := avatarDecodeSlot(gone, need)
			if err == nil {
				release()
			}
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("%s: err = %v; want it to wait", what, err)
			}
		}
	}

	release := take(large)
	waits("a small decode beside a large one", small)
	waits("a second large decode", large)
	release()

	first := take(small)
	waits("a large decode beside a small one", large)
	second := take(small) // the large one that gave up holds no place
	waits("a third small decode", small)
	waits("a large decode beside two small ones", large)
	first()

	// A waiting large decode keeps the place it has, so that small ones that
	// keep coming cannot starve it.
	got := make(chan error, 1)
	go func() {
		release, err := avatarDecodeSlot(context.Background(), large)
		if err == nil {
			release()
		}
		got <- err
	}()
	for deadline := time.Now().Add(30 * time.Second); len(avatarDecodes) < maxAvatarDecodes; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("a waiting large decode does not take the free place")
		}
	}
	waits("a small decode that comes after a waiting large one", small)
	second()
	if err := <-got; err != nil {
		t.Fatal(err)
	}
	if len(avatarDecodes) != 0 || len(largeAvatarDecode) != 0 {
		t.Fatalf("slots still held: %d of any size, %d large", len(avatarDecodes), len(largeAvatarDecode))
	}
}

// Large and small decodes that keep coming all get their turn: no two large
// ones wait for each other with a part of the places.
func TestAvatarDecodeSlotsAllGetTurns(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	const workers, turns = 4, 10 // of each size
	var (
		wg      sync.WaitGroup
		running atomic.Int64 // places in use
		waiting atomic.Int64 // workers short of their turns
	)
	waiting.Store(2 * workers)
	for i := range 2 * workers {
		need, places := int64(smallAvatarDecode), int64(1)
		if i%2 == 0 {
			need, places = need+1, maxAvatarDecodes
		}
		wg.Go(func() {
			// Each goes on until all have had their turns, to keep the pressure up.
			for n := 1; waiting.Load() > 0; n++ {
				release, err := avatarDecodeSlot(ctx, need)
				if err != nil {
					t.Errorf("a decode of %d bytes got %d of %d turns: %v", need, n-1, turns, err)
					return
				}
				if used := running.Add(places); used > maxAvatarDecodes {
					t.Errorf("decodes that need %d places run in %d", used, maxAvatarDecodes)
				}
				runtime.Gosched()
				running.Add(-places)
				release()
				if n == turns {
					waiting.Add(-1)
				}
			}
		})
	}
	wg.Wait()
}

// Security: a caller has at most its share of the places for images, queues for
// no more than that, and leaves nothing behind.
func TestAvatarImageShares(t *testing.T) {
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	patient, stop := context.WithTimeout(context.Background(), time.Minute)
	defer stop()
	var shares avatarShares
	take := func(caller string) func() {
		t.Helper()
		release, err := shares.take(patient, caller)
		if err != nil {
			t.Fatalf("%s got no place: %v", caller, err)
		}
		release = sync.OnceFunc(release)
		t.Cleanup(release)
		return release
	}
	waits := func(caller string, held int) {
		t.Helper()
		// The loop is because select may notice the cancelled context first.
		for range 50 {
			release, err := shares.take(gone, caller)
			if err == nil {
				release()
			}
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("%s: err = %v; want it to wait", caller, err)
			}
		}
		if len(avatarImages) != held {
			t.Fatalf("%d places taken, want %d", len(avatarImages), held)
		}
	}

	var releases []func()
	for range MaxAvatarImagesPerCaller {
		releases = append(releases, take("a"))
	}
	waits("a", MaxAvatarImagesPerCaller)
	// A place given back frees one place, not the caller's whole share.
	releases[0]()
	releases[0] = take("a")
	waits("a", MaxAvatarImagesPerCaller)
	got := make(chan error, 1)
	go func() {
		release, err := shares.take(patient, "a")
		if err == nil {
			release()
		}
		got <- err
	}()
	for i := len(releases); i < MaxAvatarImages; i++ {
		releases = append(releases, take(string(rune('b'+i))))
	}
	waits("z", MaxAvatarImages)
	if s := shares.shares["z"]; s != nil {
		t.Fatalf("a caller that gave up is still counted: %+v", s)
	}
	// One that has a place and gave up waiting for its next can still get it.
	last := len(releases) - 1
	waits(string(rune('b'+last)), MaxAvatarImages)
	releases[last-1]()
	releases = append(releases, take(string(rune('b'+last))))
	for _, release := range releases {
		release()
	}
	if err := <-got; err != nil {
		t.Fatal(err)
	}
	if len(shares.shares) != 0 || len(avatarImages) != 0 {
		t.Fatalf("%d callers still counted and %d places taken; want none", len(shares.shares), len(avatarImages))
	}
}

// A peer's images count for the peer whichever credential it uses; a principal
// or the operator has one share for all the peers it acts for.
func TestAvatarCaller(t *testing.T) {
	for want, callers := range map[string][]auth.Caller{
		"peer_a": {{Kind: "peer", PeerID: "peer_a", PrincipalID: "prn_a"}, {Kind: "principal", PeerID: "peer_a", PrincipalID: "prn_a"}},
		"prn_a":  {{Kind: "principal", PrincipalID: "prn_a"}},
		"prn_b":  {{Kind: "principal", PrincipalID: "prn_b"}},
		"prn_op": {{Kind: "operator", PeerID: "peer_op", PrincipalID: "prn_op"}, {Kind: "operator", PrincipalID: "prn_op"}},
	} {
		for _, c := range callers {
			if got := avatarCaller(c); got != want {
				t.Errorf("%+v counts as %q, want %q", c, got, want)
			}
		}
	}
}

// An upload that finds no decode place in time is told to come back: an answer
// after the server's write timeout would never reach it.
func TestNormalizeAvatarWaitEnds(t *testing.T) {
	encode := func(side int) []byte {
		var b bytes.Buffer
		if err := png.Encode(&b, image.NewNRGBA(image.Rect(0, 0, side, side))); err != nil {
			t.Fatal(err)
		}
		return b.Bytes()
	}
	small, large := encode(64), encode(1500)
	busy := func(what string, data []byte) {
		t.Helper()
		_, err := normalizeAvatar(context.Background(), 10*time.Millisecond, data)
		var e *APIError
		if !errors.As(err, &e) || e.Status != http.StatusTooManyRequests || e.Code != "avatar_busy" {
			t.Fatalf("%s: err = %v; want 429 avatar_busy", what, err)
		}
		if secs, ok := e.Details["retry_after_seconds"].(int); !ok || secs < 1 {
			t.Fatalf("%s: details = %v; want retry_after_seconds", what, e.Details)
		}
	}
	for _, need := range []int64{smallAvatarDecode, smallAvatarDecode + 1} {
		release, err := avatarDecodeSlot(context.Background(), need)
		if err != nil {
			t.Fatal(err)
		}
		release = sync.OnceFunc(release)
		t.Cleanup(release)
		busy("a large image", large)
		if need > smallAvatarDecode {
			busy("a small image", small)
		}
		release()
		if len(avatarDecodes) != 0 || len(largeAvatarDecode) != 0 {
			t.Fatalf("places still held: %d of any size, %d large", len(avatarDecodes), len(largeAvatarDecode))
		}
		for _, data := range [][]byte{small, large} {
			if _, err := normalizeAvatar(context.Background(), time.Minute, data); err != nil {
				t.Fatalf("with every place free: %v", err)
			}
		}
	}
}

// Security: what a large decode leaves behind is collected before the next one
// may start, so uploads in a row do not add up.
func TestNormalizeAvatarFreesLargeDecode(t *testing.T) {
	var b bytes.Buffer
	if err := png.Encode(&b, image.NewNRGBA(image.Rect(0, 0, 3000, 3000))); err != nil { // 36 MB
		t.Fatal(err)
	}
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	if _, err := normalizeAvatar(context.Background(), time.Minute, b.Bytes()); err != nil {
		t.Fatal(err)
	}
	runtime.ReadMemStats(&after)
	if after.HeapAlloc > before.HeapAlloc+18<<20 {
		t.Fatalf("a large decode left the heap at %d MiB; it was %d", after.HeapAlloc>>20, before.HeapAlloc>>20)
	}
}

// Security: normalizeAvatar decides what runs alone by what the image takes to
// decode, which for a lossless WebP has little to do with its size.
func TestNormalizeAvatarRunsLargeDecodesAlone(t *testing.T) {
	encode := func(side int) []byte {
		var b bytes.Buffer
		if err := png.Encode(&b, image.NewNRGBA(image.Rect(0, 0, side, side))); err != nil {
			t.Fatal(err)
		}
		return b.Bytes()
	}
	webp, err := os.ReadFile("../avatar/testdata/alpha.webp") // lossless, 40x40
	if err != nil {
		t.Fatal(err)
	}
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	release, err := avatarDecodeSlot(context.Background(), smallAvatarDecode)
	if err != nil {
		t.Fatal(err)
	}
	release = sync.OnceFunc(release)
	defer release()
	for name, data := range map[string][]byte{"large PNG": encode(1500), "lossless WebP": webp} {
		// The loop is because select may notice the cancelled context first.
		for range 20 {
			if _, err := normalizeAvatar(gone, time.Minute, data); !errors.Is(err, context.Canceled) {
				t.Fatalf("%s beside a small decode: err = %v; want it to wait", name, err)
			}
		}
	}
	if _, err := normalizeAvatar(context.Background(), time.Minute, encode(64)); err != nil {
		t.Fatalf("small PNG beside a small decode: %v", err)
	}
	release()
	if _, err := normalizeAvatar(context.Background(), time.Minute, webp); err != nil {
		t.Fatalf("lossless WebP with nothing beside it: %v", err)
	}
}
