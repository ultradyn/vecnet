package avatar

import (
	"bytes"
	"errors"
)

// maxScans caps the scans of a JPEG. Each makes the decoder walk every block
// again, however short its data; progressive files have about 10.
const maxScans = 100

// jpegFrame is what a JPEG's markers say about the memory image/jpeg needs
// to decode it.
type jpegFrame struct {
	width, height int
	progressive   bool
	comps         []jpegComponent
	jfif          bool
	adobeRGB      bool // an Adobe marker whose transform is 0
	scans         int  // counted to maxScans+1
}

type jpegComponent struct {
	id   byte
	h, v int // sampling factors
}

// jpegBytes is the memory image/jpeg holds to decode data, a JPEG declaring
// w×h: the picture's planes, 256 bytes for each 8×8 block of a progressive
// file's coefficients, and a second image when it converts CMYK, YCCK or RGB.
// Short-lived garbage comes on top: the decoder allocates a little at every
// restart marker, which adds up in a file with one after each block.
// A header it cannot read is charged as the most expensive kind, a progressive
// CMYK file. More than maxScans scans is an error.
func jpegBytes(data []byte, w, h int) (int64, error) {
	f, ok := scanJPEG(data)
	if f.scans > maxScans {
		return 0, errors.New("too many scans")
	}
	if !ok || f.width != w || f.height != h {
		full := jpegComponent{h: 1, v: 1}
		f = jpegFrame{width: w, height: h, progressive: true, comps: []jpegComponent{full, full, full, full}}
	}
	maxH, maxV := 1, 1
	for _, c := range f.comps {
		maxH, maxV = max(maxH, c.h), max(maxV, c.v)
	}
	// Every allocation covers whole MCUs, not just the declared pixels.
	mcus := int64((w+8*maxH-1)/(8*maxH)) * int64((h+8*maxV-1)/(8*maxV))
	var planes, blocks int64 // 8×8 blocks in one MCU
	for i, c := range f.comps {
		blocks += int64(c.h * c.v)
		if i < 3 && len(f.comps) > 1 && !f.standardSampling(maxH, maxV) {
			c.h, c.v = maxH, maxV
		}
		planes += int64(c.h * c.v)
	}
	need := 64 * planes * mcus
	if f.progressive {
		need += 256 * blocks * mcus
	}
	if f.converted() {
		need += 4 * int64(w) * int64(h)
	}
	return need, nil
}

// standardSampling reports sampling that image/jpeg stores as it is. With any
// other it expands the three colour planes to full size.
func (f *jpegFrame) standardSampling(maxH, maxV int) bool {
	y, cb, cr := f.comps[0], f.comps[1], f.comps[2]
	if cb.h != cr.h || cb.v != cr.v || y.h != maxH || y.v != maxV {
		return false
	}
	switch [2]int{maxH / cb.h, maxV / cb.v} {
	case [2]int{1, 1}, [2]int{1, 2}, [2]int{2, 1}, [2]int{2, 2}, [2]int{4, 1}, [2]int{4, 2}:
		return true
	}
	return false
}

// converted reports a file whose planes image/jpeg copies into a second image
// of 4 bytes a pixel.
func (f *jpegFrame) converted() bool {
	switch len(f.comps) {
	case 4:
		return true
	case 3:
		return !f.jfif && (f.adobeRGB || f.comps[0].id == 'R' && f.comps[1].id == 'G' && f.comps[2].id == 'B')
	}
	return false
}

// scanJPEG walks data's markers as image/jpeg does, skipping the same stray
// and fill bytes, so a file cannot show it one frame and the decoder another.
// It goes on past the scans, because an application marker there still decides
// whether the decoder converts the picture. ok is false when the header, up
// to the first scan, does not parse.
func scanJPEG(data []byte) (f jpegFrame, ok bool) {
	rest := data[min(2, len(data)):]
	for {
		i := bytes.IndexByte(rest, 0xff)
		if i < 0 || i+1 >= len(rest) {
			return f, f.scans > 0
		}
		marker := rest[i+1]
		rest = rest[i+2:]
		for marker == 0xff { // fill bytes
			if len(rest) == 0 {
				return f, f.scans > 0
			}
			marker, rest = rest[0], rest[1:]
		}
		if marker == 0x00 || (0xd0 <= marker && marker <= 0xd7) { // stuffing, RSTn
			continue
		}
		if marker == 0xd9 || len(rest) < 2 { // EOI
			return f, f.scans > 0
		}
		n := int(rest[0])<<8 | int(rest[1])
		if n < 2 || n > len(rest) {
			return f, f.scans > 0
		}
		seg := rest[2:n]
		rest = rest[n:]
		switch marker {
		case 0xc0, 0xc1, 0xc2: // SOF0 to SOF2
			if f.comps != nil || !f.readSOF(seg) {
				return f, f.scans > 0
			}
			f.progressive = marker == 0xc2
		case 0xda: // SOS
			if f.comps == nil {
				return f, false
			}
			if f.scans++; f.scans > maxScans {
				return f, true
			}
		case 0xe0: // APP0
			if len(seg) >= 5 {
				f.jfif = string(seg[:5]) == "JFIF\x00"
			}
		case 0xee: // APP14
			if len(seg) >= 12 && string(seg[:5]) == "Adobe" {
				f.adobeRGB = seg[11] == 0
			}
		}
	}
}

// readSOF reads a frame header's segment.
func (f *jpegFrame) readSOF(seg []byte) bool {
	if len(seg) < 6 || len(seg) != 6+3*int(seg[5]) {
		return false
	}
	switch seg[5] {
	case 1, 3, 4:
	default:
		return false
	}
	f.height, f.width = int(seg[1])<<8|int(seg[2]), int(seg[3])<<8|int(seg[4])
	comps := make([]jpegComponent, seg[5])
	for i := range comps {
		c := jpegComponent{id: seg[6+3*i], h: int(seg[7+3*i] >> 4), v: int(seg[7+3*i] & 0x0f)}
		if c.h < 1 || c.h > 4 || c.v < 1 || c.v > 4 {
			return false
		}
		if len(comps) == 1 { // the decoder ignores a lone component's factors
			c.h, c.v = 1, 1
		}
		comps[i] = c
	}
	f.comps = comps
	return true
}
