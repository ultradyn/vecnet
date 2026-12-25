package avatar

import (
	"encoding/binary"
	"errors"
	"os"
	"testing"
)

// bitWriter writes a lossless WebP's bit stream, low bits first.
type bitWriter struct {
	b []byte
	n int
}

func (b *bitWriter) put(v, n int) {
	for i := range n {
		if b.n%8 == 0 {
			b.b = append(b.b, 0)
		}
		b.b[b.n/8] |= byte(v>>i&1) << (b.n % 8)
		b.n++
	}
}

// code writes an 8-bit prefix code, which goes high bit first.
func (b *bitWriter) code(v int) {
	for i := 7; i >= 0; i-- {
		b.put(v>>i, 1)
	}
}

// tree writes a Huffman tree of n symbols with codes of length bits, then
// longer symbols with codes one bit longer.
func (b *bitWriter) tree(length, n, longer int) {
	b.put(0, 1)
	b.put(15, 4) // all 19 lengths of the code that the lengths are written in
	for _, l := range []int{17, 18, 0, 1, 2, 3, 4, 5, 16, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15} {
		if l == length || l == length+1 {
			b.put(1, 3)
		} else {
			b.put(0, 3)
		}
	}
	b.put(1, 1) // the number of symbols follows, in 2+2*5 bits
	b.put(5, 3)
	b.put(n+longer-2, 12)
	for range n {
		b.put(0, 1)
	}
	for range longer {
		b.put(1, 1)
	}
}

// leaf writes a tree whose only symbol is 0, which takes no bits to code.
func (b *bitWriter) leaf() { b.put(1, 4) }

// webpGroups is a lossless WebP of w×h black pixels with the given number of
// Huffman groups, each as large as the format allows: one for every 4×4 tile.
func webpGroups(w, h, groups int) []byte {
	b := &bitWriter{}
	b.put(0x2f, 8)
	b.put(w-1, 14)
	b.put(h-1, 14)
	b.put(0, 4)
	b.put(0, 1)  // no transform
	b.put(1, 1)  // a colour cache
	b.put(11, 4) // of 2048 entries, which are 2048 more symbols in a tree
	b.put(1, 1)  // several groups
	b.put(0, 3)  // for tiles of 4×4 pixels
	b.put(0, 1)  // the picture that maps tiles to groups has no colour cache
	b.tree(8, 256, 0)
	b.tree(8, 256, 0)
	for range 3 {
		b.leaf()
	}
	for i := range (w + 3) / 4 * ((h + 3) / 4) {
		g := min(i, groups-1)
		b.code(g & 0xff)
		b.code(g >> 8)
	}
	for range groups {
		b.tree(11, 1768, 560)
		for range 3 {
			b.tree(8, 256, 0)
		}
		b.leaf()
	}
	pixels := make([]byte, w*h*(11+3*8)/8+1)
	return webpFile(webpChunk("VP8L", append(b.b, pixels...)))
}

func webpChunk(id string, data []byte) []byte {
	out := append(binary.LittleEndian.AppendUint32([]byte(id), uint32(len(data))), data...)
	return append(out, make([]byte, len(data)%2)...)
}

func webpFile(chunks ...[]byte) []byte {
	body := []byte("WEBP")
	for _, c := range chunks {
		body = append(body, c...)
	}
	return append(binary.LittleEndian.AppendUint32([]byte("RIFF"), uint32(len(body))), body...)
}

// Security: a lossless WebP is charged for its Huffman trees, which take 200
// MB in the worst file whatever the size of its picture, so the hub never
// decodes it as a small image.
func TestDecodeBytesChargesWebPTrees(t *testing.T) {
	data := webpGroups(208, 200, 2600)
	need, err := DecodeBytes(data)
	if err != nil {
		t.Fatal(err)
	}
	got := allocated(func() { _, err = Normalize(data) })
	if err != nil {
		t.Fatal(err)
	}
	if got < 150<<20 {
		t.Fatalf("the fixture allocated only %d MiB; it should be the worst case", got>>20)
	}
	if got > need {
		t.Fatalf("decoding %d bytes of input allocated %d bytes, charged %d", len(data), got, need)
	}
}

// The alpha plane of a lossy WebP may be lossless data too; a lossy one
// without it is charged for its picture alone.
func TestDecodeBytesWebPKinds(t *testing.T) {
	photo, err := os.ReadFile("testdata/photo.webp") // 96x64, one VP8 chunk
	if err != nil {
		t.Fatal(err)
	}
	lossy := photo[12:]
	extended := webpChunk("VP8X", []byte{0x10, 0, 0, 0, 95, 0, 0, 63, 0, 0}) // with alpha
	for name, c := range map[string]struct {
		data     []byte
		min, max int64
	}{
		"lossy":            {photo, 4 * 96 * 64, 4 * 96 * 64},
		"lossy with alpha": {webpFile(extended, webpChunk("ALPH", []byte{1}), lossy), 200 << 20, 1 << 30},
	} {
		if need, err := DecodeBytes(c.data); err != nil || need < c.min || need > c.max {
			t.Errorf("%s: charged %d bytes, err %v; want %d to %d", name, need, err, c.min, c.max)
		}
	}
}

// Security: the lossy decoder allocates the length that a file declares before
// it finds the data missing, so such a file is refused from its header.
func TestNormalizeRefusesMissingWebPData(t *testing.T) {
	// A 16x16 frame whose first partition says that 8 more follow, each of
	// 16 MiB. None is there.
	const partitions = 8*(1<<24-1) - 8
	first := []byte{0x00, 0x03, 0, 0, 0, 0, 0, 0}
	frame := append([]byte{1 << 4, byte(len(first) >> 3), 0, 0x9d, 0x01, 0x2a, 16, 0, 16, 0}, first...)
	for range 7 {
		frame = append(frame, 0xff, 0xff, 0xff)
	}
	lossy := webpChunk("VP8 ", frame)
	binary.LittleEndian.PutUint32(lossy[4:], uint32(len(frame)+partitions))
	extended := webpChunk("VP8X", []byte{0x10, 0, 0, 0, 15, 0, 0, 15, 0, 0})
	alpha := webpChunk("ALPH", make([]byte, 1+16*16)) // stored as it is
	for name, chunks := range map[string][][]byte{
		"lossy":            {lossy},
		"lossy with alpha": {extended, alpha, lossy},
	} {
		data := webpFile(chunks...)
		binary.LittleEndian.PutUint32(data[4:], uint32(len(data)-8+partitions))
		var err error
		n := allocated(func() { _, err = Normalize(data) })
		if !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: err = %v; want ErrInvalid", name, err)
		}
		if n > 1<<20 {
			t.Errorf("%s: refusing %d bytes of input allocated %d MiB", name, len(data), n>>20)
		}
	}
}

// A file cut off after its picture still decodes.
func TestNormalizeAcceptsCutWebPMetadata(t *testing.T) {
	photo, err := os.ReadFile("testdata/photo.webp")
	if err != nil {
		t.Fatal(err)
	}
	data := webpFile(photo[12:], webpChunk("EXIF", make([]byte, 100)))
	if _, err := Normalize(data[:len(data)-50]); err != nil {
		t.Fatal(err)
	}
}
