package avatar

import (
	"bytes"
	"errors"
	"image/jpeg"
	"runtime"
	"strings"
	"testing"
)

// testJPEG describes a JPEG whose every block is flat: its entropy data is
// all zero bits, so even a full 16 MP file is small and quick to build.
type testJPEG struct {
	sof    byte   // 0xc0 baseline, 0xc2 progressive
	w, h   int    // declared size
	ids    string // component ids, one byte each
	hv     []byte // sampling factors, one byte each
	before []byte // bytes between SOI and the frame header
	after  []byte // bytes between the frame header and the first scan
	end    []byte // bytes between the last scan and EOI
}

const ycc = "\x01\x02\x03"

func segment(marker byte, data ...byte) []byte {
	n := len(data) + 2
	return append([]byte{0xff, marker, byte(n >> 8), byte(n)}, data...)
}

// adobe is an APP14 segment: transform 0 is RGB or CMYK, 1 YCbCr, 2 YCCK.
func adobe(transform byte) []byte {
	return segment(0xee, append([]byte("Adobe\x00\x64\x00\x00\x00\x00"), transform)...)
}

func jfif() []byte { return segment(0xe0, []byte("JFIF\x00\x01\x02\x00\x00\x01\x00\x01\x00\x00")...) }

// frame is the file up to its first scan.
func (j testJPEG) frame() []byte {
	out := append([]byte{0xff, 0xd8}, j.before...)
	sof := []byte{8, byte(j.h >> 8), byte(j.h), byte(j.w >> 8), byte(j.w), byte(len(j.ids))}
	for i := range j.ids {
		sof = append(sof, j.ids[i], j.hv[i], 0)
	}
	out = append(out, segment(j.sof, sof...)...)
	return append(out, j.after...)
}

func (j testJPEG) scanHeader(ids string) []byte {
	sos := []byte{byte(len(ids))}
	for i := range ids {
		sos = append(sos, ids[i], 0)
	}
	if j.sof == 0xc2 {
		sos = append(sos, 0, 0, 0) // the DC coefficients only
	} else {
		sos = append(sos, 0, 63, 0)
	}
	return segment(0xda, sos...)
}

// stub is the frame, one scan header naming every component, and no data.
func (j testJPEG) stub() []byte { return append(j.frame(), j.scanHeader(j.ids)...) }

// full is a file that decodes: one scan per component, every code zero.
func (j testJPEG) full() []byte {
	out := j.frame()
	for _, class := range []byte{0x00, 0x10} { // the DC and AC tables: code 0 means 0
		out = append(out, segment(0xc4, append([]byte{class, 1}, make([]byte, 16)...)...)...)
	}
	for i := range j.ids {
		out = append(out, j.scanHeader(j.ids[i:i+1])...)
		// At most one block for every 8x8 pixels, rounded up to whole MCUs
		// of 32x32, and at most two codes of one bit for each.
		out = append(out, make([]byte, (j.w+31)/8*((j.h+31)/8)/4+8)...)
	}
	return append(append(out, j.end...), 0xff, 0xd9)
}

// allocated is the bytes f allocates in all, freed or not.
func allocated(f func()) int64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	f()
	runtime.ReadMemStats(&after)
	return int64(after.TotalAlloc - before.TotalAlloc)
}

// Security: what the JPEG decoder holds besides the picture (a progressive
// file's coefficients, the second image of CMYK and RGB files) is charged
// from the header, so a file of a few dozen bytes cannot make it allocate
// hundreds of megabytes.
func TestNormalizeChargesJPEGDecoding(t *testing.T) {
	const side = 4096
	flat := []byte{0x11, 0x11, 0x11, 0x11}
	for name, j := range map[string]testJPEG{
		"progressive gray":            {sof: 0xc2, ids: "\x01", hv: flat},
		"progressive 4:4:4":           {sof: 0xc2, ids: ycc, hv: flat},
		"progressive 4:2:0":           {sof: 0xc2, ids: ycc, hv: []byte{0x22, 0x11, 0x11}},
		"progressive cmyk":            {sof: 0xc2, ids: "CMYK", hv: flat, before: adobe(0)},
		"baseline cmyk":               {sof: 0xc0, ids: "CMYK", hv: flat, before: adobe(0)},
		"baseline ycck":               {sof: 0xc0, ids: "\x01\x02\x03\x04", hv: []byte{0x22, 0x11, 0x11, 0x22}, before: adobe(2)},
		"extended cmyk":               {sof: 0xc1, ids: "CMYK", hv: flat, before: adobe(0)},
		"baseline adobe rgb":          {sof: 0xc0, ids: ycc, hv: flat, before: adobe(0)},
		"baseline ids rgb":            {sof: 0xc0, ids: "RGB", hv: flat},
		"adobe rgb after the frame":   {sof: 0xc0, ids: ycc, hv: flat, after: adobe(0)},
		"adobe rgb after jfif undone": {sof: 0xc0, ids: ycc, hv: flat, before: jfif(), after: append(segment(0xe0, []byte("none!")...), adobe(0)...)},
		"adobe rgb after the scans":   {sof: 0xc0, ids: ycc, hv: flat, end: adobe(0)},
		// Go's decoder skips each of these on its way to the frame header.
		"stray bytes":   {sof: 0xc2, ids: ycc, hv: flat, before: append(segment(0xfe, 'x'), "\x01\x02\xff\x00stray\xff\xd3"...)},
		"fill bytes":    {sof: 0xc2, ids: ycc, hv: flat, before: []byte("\xff\xff\xff\xff")},
		"decoy comment": {sof: 0xc2, ids: ycc, hv: flat, before: segment(0xfe, testJPEG{sof: 0xc0, w: 8, h: 8, ids: ycc, hv: flat}.frame()[2:]...)},
	} {
		t.Run(name, func(t *testing.T) {
			j.w, j.h = side, side
			data := j.stub()
			if j.end != nil {
				data = j.full()
			}
			var err error
			n := allocated(func() { _, err = Normalize(data) })
			if !errors.Is(err, ErrDimensions) {
				t.Errorf("err = %v; want ErrDimensions", err)
			}
			if n > 1<<20 {
				t.Errorf("refusing %d bytes of input allocated %d MiB", len(data), n>>20)
			}
		})
	}
}

// The charge is what image/jpeg really allocates, for every kind of file and
// at sizes that are not whole MCUs.
func TestJPEGBytesMatchesDecoder(t *testing.T) {
	for name, j := range map[string]testJPEG{
		"gray":              {ids: "\x01", hv: []byte{0x22}},
		"4:4:4":             {ids: ycc, hv: []byte{0x11, 0x11, 0x11}, before: jfif()},
		"4:4:4 doubled":     {ids: ycc, hv: []byte{0x22, 0x22, 0x22}},
		"4:4:0":             {ids: ycc, hv: []byte{0x12, 0x11, 0x11}},
		"4:2:2":             {ids: ycc, hv: []byte{0x21, 0x11, 0x11}, before: adobe(1)},
		"4:2:0":             {ids: ycc, hv: []byte{0x22, 0x11, 0x11}, before: jfif()},
		"4:1:1":             {ids: ycc, hv: []byte{0x41, 0x11, 0x11}},
		"4:1:0":             {ids: ycc, hv: []byte{0x42, 0x11, 0x11}},
		"1x4 luma":          {ids: ycc, hv: []byte{0x14, 0x11, 0x11}},
		"uneven chroma":     {ids: ycc, hv: []byte{0x22, 0x21, 0x11}},
		"chroma over luma":  {ids: ycc, hv: []byte{0x11, 0x22, 0x11}},
		"cmyk":              {ids: "CMYK", hv: []byte{0x11, 0x11, 0x11, 0x11}, before: adobe(0)},
		"cmyk 4:2:0":        {ids: "CMYK", hv: []byte{0x22, 0x11, 0x11, 0x22}, before: adobe(0)},
		"ycck":              {ids: "CMYK", hv: []byte{0x11, 0x11, 0x11, 0x11}, before: adobe(2)},
		"adobe rgb":         {ids: ycc, hv: []byte{0x11, 0x11, 0x11}, before: adobe(0)},
		"adobe rgb 4:2:0":   {ids: ycc, hv: []byte{0x22, 0x11, 0x11}, before: adobe(0)},
		"rgb by ids":        {ids: "RGB", hv: []byte{0x11, 0x11, 0x11}, before: adobe(1)},
		"jfif beats adobe":  {ids: ycc, hv: []byte{0x11, 0x11, 0x11}, before: append(jfif(), adobe(0)...)},
		"adobe at the end":  {ids: ycc, hv: []byte{0x11, 0x11, 0x11}, end: adobe(0)},
		"adobe then ycbcr":  {ids: ycc, hv: []byte{0x11, 0x11, 0x11}, before: adobe(0), end: adobe(1)},
		"fill bytes":        {ids: ycc, hv: []byte{0x22, 0x11, 0x11}, before: []byte("\xff\xff\xff"), after: []byte("\xff")},
		"stray bytes":       {ids: ycc, hv: []byte{0x22, 0x11, 0x11}, before: append(segment(0xfe, 'x'), "\x01\x02\xff\x00stray\xff\xd3"...)},
		"short app markers": {ids: ycc, hv: []byte{0x11, 0x11, 0x11}, before: append(segment(0xe0, []byte("JFIF")...), segment(0xee, []byte("Adobe\x00\x00\x00\x00\x00\x00")...)...)},
	} {
		for _, sof := range []byte{0xc0, 0xc1, 0xc2} {
			t.Run(name+map[byte]string{0xc0: " baseline", 0xc1: " extended", 0xc2: " progressive"}[sof], func(t *testing.T) {
				j.sof, j.w, j.h = sof, 601, 433
				data := j.full()
				var err error
				got := allocated(func() { _, err = jpeg.Decode(bytes.NewReader(data)) })
				if err != nil && strings.Contains(err.Error(), "subsampling ratio") {
					t.Skip("this Go version refuses the sampling: ", err)
				}
				if err != nil {
					t.Fatal(err)
				}
				// The slack is the decoder's own tables and page rounding.
				if want, err := jpegBytes(data, j.w, j.h); err != nil || got < want || got > want+128<<10 {
					t.Fatalf("decoding allocated %d bytes, charged %d, err %v", got, want, err)
				}
			})
		}
	}
}

// A header the scan cannot read costs the most: here the decoder's own config
// read stops at the frame, before the broken segment.
func TestJPEGBytesUnreadableHeader(t *testing.T) {
	j := testJPEG{sof: 0xc0, w: 800, h: 800, ids: ycc, hv: []byte{0x11, 0x11, 0x11}, before: jfif()}
	if got, err := jpegBytes(j.stub(), 800, 800); err != nil || got != 3*800*800 {
		t.Fatalf("a readable header is charged %d bytes, err %v; want 3 a pixel", got, err)
	}
	for name, after := range map[string][]byte{
		"short length":    {0xff, 0xdb, 0x00, 0x01},
		"past the end":    {0xff, 0xdb, 0xff, 0xff},
		"second frame":    segment(0xc0, 8, 0, 8, 0, 8, 1, 1, 0x11, 0),
		"same size again": segment(0xc0, 8, 800>>8, 800&0xff, 800>>8, 800&0xff, 1, 1, 0x11, 0),
		"end before scan": {0xff, 0xd9},
	} {
		j.after = after
		if got, err := jpegBytes(j.stub(), 800, 800); err != nil || got != 24*800*800 {
			t.Errorf("%s: charged %d bytes, err %v; want 24 a pixel", name, got, err)
		}
		j.w, j.h = 3000, 3000
		if _, err := Normalize(j.stub()); !errors.Is(err, ErrDecodedBytes) || !errors.Is(err, ErrDimensions) {
			t.Errorf("%s at 9 MP: err = %v; want ErrDecodedBytes, an ErrDimensions", name, err)
		}
		j.w, j.h = 800, 800
		if _, err := Normalize(j.stub()); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s at 800x800: err = %v; want ErrInvalid", name, err)
		}
	}
}

// Security: the decoder refuses a second frame only when it gets there, after
// it has decoded the first, so a cheaper frame behind the scans must not lower
// the charge.
func TestJPEGBytesKeepsFirstFrame(t *testing.T) {
	first := testJPEG{sof: 0xc2, w: 1000, h: 1000, ids: ycc, hv: []byte{0x11, 0x11, 0x11}, before: jfif()}
	second := testJPEG{sof: 0xc0, w: 1000, h: 1000, ids: "\x01", hv: []byte{0x11}}
	data := append(first.stub(), second.stub()[2:]...)
	if got, err := jpegBytes(data, 1000, 1000); err != nil || got != 15*1000*1000 {
		t.Errorf("charged %d bytes, err %v; want 15 a pixel, the first frame's", got, err)
	}
}

// Security: a scan of a few bytes can still walk every block, so a small file
// with thousands of them would hold the decoder for a long time.
func TestDecodeBytesLimitsJPEGScans(t *testing.T) {
	j := testJPEG{sof: 0xc2, w: 3648, h: 3648, ids: "\x01", hv: []byte{0x11}, before: jfif()}
	scans := func(n int) []byte { return append(j.frame(), bytes.Repeat(j.scanHeader(j.ids), n)...) }
	if _, err := DecodeBytes(scans(maxScans)); err != nil {
		t.Errorf("%d scans: %v", maxScans, err)
	}
	if _, err := DecodeBytes(scans(maxScans + 1)); !errors.Is(err, ErrInvalid) {
		t.Errorf("%d scans: err = %v; want ErrInvalid", maxScans+1, err)
	}
}

// Ordinary photos still fit: 16 MP baseline, 12 MP progressive gray, 8 MP
// progressive 4:2:0 and 4 MP progressive 4:4:4.
func TestDecodeBytesAcceptsOrdinaryJPEGs(t *testing.T) {
	for name, j := range map[string]testJPEG{
		"baseline 4:4:4":    {sof: 0xc0, w: 4096, h: 4096, ids: ycc, hv: []byte{0x11, 0x11, 0x11}, before: jfif()},
		"baseline 4:2:0":    {sof: 0xc0, w: 4096, h: 4096, ids: ycc, hv: []byte{0x22, 0x11, 0x11}, before: jfif()},
		"progressive gray":  {sof: 0xc2, w: 4000, h: 3000, ids: "\x01", hv: []byte{0x11}, before: jfif()},
		"progressive 4:2:0": {sof: 0xc2, w: 3264, h: 2448, ids: ycc, hv: []byte{0x22, 0x11, 0x11}, before: jfif()},
		"progressive 4:4:4": {sof: 0xc2, w: 2048, h: 2048, ids: ycc, hv: []byte{0x11, 0x11, 0x11}, before: jfif()},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := DecodeBytes(j.stub()); err != nil {
				t.Fatal(err)
			}
		})
	}
}
