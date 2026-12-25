package avatar

import (
	"encoding/binary"
	"errors"
)

// webpTrees is a little over the most that x/image/vp8l allocates for the
// Huffman trees of one picture: it accepts 2600 groups of 5 trees, whatever
// the picture's size, and a group of the largest trees takes 82 kB.
const webpTrees = 2600 * 90 << 10

// webpTreeBytes is webpTrees when data, a WebP, may hold lossless data (a VP8L
// picture, or the ALPH plane of a lossy one), else 0. Counting the groups that
// a file really has would take decoding it. A lossy picture cut short is an
// error, because its decoder allocates the length that the file declares
// before it reads the data.
func webpTreeBytes(data []byte) (trees int64, err error) {
	for rest := data[12:]; len(rest) >= 8; {
		id, n := string(rest[:4]), int64(binary.LittleEndian.Uint32(rest[4:]))
		rest = rest[8:]
		switch id {
		case "VP8L":
			return webpTrees, nil
		case "ALPH":
			trees = webpTrees
		case "VP8 ":
			if n > int64(len(rest)) {
				return 0, errors.New("picture data cut short")
			}
			return trees, nil
		}
		n += n % 2 // chunks are padded to an even length
		if n > int64(len(rest)) {
			break
		}
		rest = rest[n:]
	}
	return trees, nil // no picture: the decoder will say so
}
