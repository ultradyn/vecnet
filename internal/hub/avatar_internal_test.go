package hub

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/png"
	"os"
	"runtime"
	"testing"
)

// Decodes of large images go one at a time, and one that waits leaves room for
// small images.
func TestAvatarDecodeSlots(t *testing.T) {
	gone, cancel := context.WithCancel(context.Background())
	cancel() // a caller that cannot wait: it gets no slot unless one is free
	large, small := int64(smallAvatarDecode+1), int64(smallAvatarDecode)

	releaseLarge, err := avatarDecodeSlot(context.Background(), large)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := avatarDecodeSlot(gone, large); !errors.Is(err, context.Canceled) {
		t.Fatalf("a second large decode: err = %v; want it to wait for the first", err)
	}
	releaseSmall, err := avatarDecodeSlot(context.Background(), small)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := avatarDecodeSlot(gone, small); !errors.Is(err, context.Canceled) {
		t.Fatalf("a third decode: err = %v; want it to wait", err)
	}
	releaseLarge()

	// A large decode that gives up on the shared places returns its own. The
	// loop is because select may notice the cancelled context first.
	releaseOther, err := avatarDecodeSlot(context.Background(), small)
	if err != nil {
		t.Fatal(err)
	}
	for range 50 {
		if _, err := avatarDecodeSlot(gone, large); !errors.Is(err, context.Canceled) {
			t.Fatalf("a large decode with both places taken: err = %v; want it to wait", err)
		}
	}
	releaseSmall()
	releaseOther()
	if len(avatarDecodes) != 0 || len(largeAvatarDecode) != 0 {
		t.Fatalf("slots still held: %d of any size, %d large", len(avatarDecodes), len(largeAvatarDecode))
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
	if _, err := normalizeAvatar(context.Background(), b.Bytes()); err != nil {
		t.Fatal(err)
	}
	runtime.ReadMemStats(&after)
	if after.HeapAlloc > before.HeapAlloc+18<<20 {
		t.Fatalf("a large decode left the heap at %d MiB; it was %d", after.HeapAlloc>>20, before.HeapAlloc>>20)
	}
}

// Security: normalizeAvatar picks the place by what the image takes to decode,
// which for a lossless WebP has little to do with its size.
func TestNormalizeAvatarWaitsForLargePlace(t *testing.T) {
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
	release, err := avatarDecodeSlot(context.Background(), smallAvatarDecode+1)
	if err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{"large PNG": encode(1500), "lossless WebP": webp} {
		// The loop is because select may notice the cancelled context first.
		for range 20 {
			if _, err := normalizeAvatar(gone, data); !errors.Is(err, context.Canceled) {
				t.Fatalf("%s with the large place taken: err = %v; want it to wait", name, err)
			}
		}
	}
	if _, err := normalizeAvatar(context.Background(), encode(64)); err != nil {
		t.Fatalf("small PNG with the large place taken: %v", err)
	}
	release()
	if _, err := normalizeAvatar(context.Background(), webp); err != nil {
		t.Fatalf("lossless WebP with the large place free: %v", err)
	}
}
