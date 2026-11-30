// Package jpegq sets the JPEG quality of the MS2131 capture chip from the
// link rate of the MJPEG viewers. The chip has no quality control; its JPEG
// encoder quantizes with two tables that the firmware loads into a table
// port at start, and the host can rewrite that port over the chip's HID
// interface. See the README.
package jpegq

import "encoding/binary"

// TableLen is the size of the chip's table port: the luma table, then the
// chroma table, 64 entries each in zigzag order, as in a JPEG DQT segment.
const TableLen = 128

// Tables is the content of the table port.
type Tables [TableLen]byte

// Stock is the quality the chip starts with; Quality(Stock) is not used.
const Stock = 0

// Qualities are the steps the controller uses, lowest first. 75 is the
// stock luma table; above 90 the frames of a busy picture reach the chip's
// frame buffer limit (about 1 MiB), which hangs its encoder until a power
// cycle.
var Qualities = [...]int{60, 65, 70, 75, 80, 85, 90} //nolint:gochecknoglobals // constant table

// MaxQuality is the highest quality the helper writes.
const MaxQuality = 90

// MinQuality is the lowest quality the helper writes.
const MinQuality = 50

var zigzag = [64]int{ //nolint:gochecknoglobals // constant table
	0, 1, 8, 16, 9, 2, 3, 10, 17, 24, 32, 25, 18, 11, 4, 5,
	12, 19, 26, 33, 40, 48, 41, 34, 27, 20, 13, 6, 7, 14, 21, 28,
	35, 42, 49, 56, 57, 50, 43, 36, 29, 22, 15, 23, 30, 37, 44, 51,
	58, 59, 52, 45, 38, 31, 39, 46, 53, 60, 61, 54, 47, 55, 62, 63,
}

// The example tables of ITU-T T.81 Annex K, in natural order.
var annexLuma = [64]int{ //nolint:gochecknoglobals // constant table
	16, 11, 10, 16, 24, 40, 51, 61,
	12, 12, 14, 19, 26, 58, 60, 55,
	14, 13, 16, 24, 40, 57, 69, 56,
	14, 17, 22, 29, 51, 87, 80, 62,
	18, 22, 37, 56, 68, 109, 103, 77,
	24, 35, 55, 64, 81, 104, 113, 92,
	49, 64, 78, 87, 103, 121, 120, 101,
	72, 92, 95, 98, 112, 100, 103, 99,
}

var annexChroma = [64]int{ //nolint:gochecknoglobals // constant table
	17, 18, 24, 47, 99, 99, 99, 99,
	18, 21, 26, 66, 99, 99, 99, 99,
	24, 26, 56, 99, 99, 99, 99, 99,
	47, 66, 99, 99, 99, 99, 99, 99,
	99, 99, 99, 99, 99, 99, 99, 99,
	99, 99, 99, 99, 99, 99, 99, 99,
	99, 99, 99, 99, 99, 99, 99, 99,
	99, 99, 99, 99, 99, 99, 99, 99,
}

// scale returns the Annex K table t scaled to quality q (1 to 100) the
// way libjpeg does, in zigzag order.
func scale(t *[64]int, q int) [64]byte {
	q = min(100, max(1, q))
	s := 200 - 2*q
	if q < 50 {
		s = 5000 / q
	}
	var out [64]byte
	for i, n := range zigzag {
		out[i] = byte(min(255, max(1, (t[n]*s+50)/100)))
	}
	return out
}

// ForQuality returns the libjpeg tables of quality q.
func ForQuality(q int) Tables {
	var t Tables
	l, c := scale(&annexLuma, q), scale(&annexChroma, q)
	copy(t[:64], l[:])
	copy(t[64:], c[:])
	return t
}

// StockTables returns what the chip's firmware loads: the quality 75 luma
// table, and a chroma table whose DC entry is 1 and whose AC entries are
// the quality 75 ones moved up by one place. The MS2130 firmware has the
// same bytes in its table ROM.
func StockTables() Tables {
	var t Tables
	l, c := scale(&annexLuma, 75), scale(&annexChroma, 75)
	copy(t[:64], l[:])
	t[64] = 1
	copy(t[65:], c[:63])
	return t
}

// TablesFor returns the tables the controller writes for q, which is
// Stock or one of Qualities.
func TablesFor(q int) Tables {
	if q == Stock {
		return StockTables()
	}
	return ForQuality(q)
}

// DQT returns the luma and chroma tables of a baseline JPEG: the 8-bit
// tables 0 and 1 of its DQT segments before the first SOS. It reports
// false if the frame does not have both.
func DQT(jpeg []byte) (Tables, bool) {
	var t Tables
	var have [2]bool
	if len(jpeg) < 4 || jpeg[0] != 0xff || jpeg[1] != 0xd8 {
		return t, false
	}
	p := 2
	for p+4 <= len(jpeg) && jpeg[p] == 0xff {
		marker := jpeg[p+1]
		n := int(binary.BigEndian.Uint16(jpeg[p+2:]))
		end := p + 2 + n
		if n < 2 || end > len(jpeg) {
			return t, false
		}
		if marker == 0xda {
			break
		}
		if marker == 0xdb {
			for q := p + 4; q < end; {
				pq, id := jpeg[q]>>4, jpeg[q]&15
				if pq != 0 {
					return t, false
				}
				if q+65 > end {
					return t, false
				}
				if id < 2 {
					copy(t[int(id)*64:int(id)*64+64], jpeg[q+1:q+65])
					have[id] = true
				}
				q += 65
			}
		}
		p = end
	}
	return t, have[0] && have[1]
}

// Estimate returns the libjpeg quality whose luma table is closest to the
// luma table of t, for logs and status.
func Estimate(t Tables) int {
	best, bestErr := 0, -1
	for q := 1; q <= 100; q++ {
		l := scale(&annexLuma, q)
		e := 0
		for i := range 64 {
			d := int(l[i]) - int(t[i])
			e += d * d
		}
		if bestErr < 0 || e < bestErr {
			best, bestErr = q, e
		}
	}
	return best
}
