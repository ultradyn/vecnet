package hub

import (
	"context"
	"errors"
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
