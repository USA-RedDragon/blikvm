package h264

// NAL unit types (Table 7-1).
const (
	NALSlice = 1
	NALIDR   = 5
	NALSEI   = 6
	NALSPS   = 7
	NALPPS   = 8
	NALAUD   = 9
)

// StartCode is the four-byte Annex B start code.
const StartCode = "\x00\x00\x00\x01"

// AppendEscaped appends rbsp to dst with emulation prevention bytes
// (7.4.1): a 0x03 is inserted after two zero bytes when the next byte is
// 0x00 to 0x03, and after a trailing zero byte.
func AppendEscaped(dst, rbsp []byte) []byte {
	zeros := 0
	for _, b := range rbsp {
		if zeros == 2 && b <= 3 {
			dst = append(dst, 3)
			zeros = 0
		}
		dst = append(dst, b)
		if b == 0 {
			zeros++
		} else {
			zeros = 0
		}
	}
	if zeros > 0 {
		dst = append(dst, 3)
	}
	return dst
}

// Unescape removes emulation prevention bytes from a NAL unit payload.
func Unescape(ebsp []byte) []byte {
	out := make([]byte, 0, len(ebsp))
	zeros := 0
	for _, b := range ebsp {
		if zeros == 2 && b == 3 {
			zeros = 0
			continue
		}
		out = append(out, b)
		if b == 0 {
			zeros++
		} else {
			zeros = 0
		}
	}
	return out
}

// NALHeader returns the one-byte NAL unit header.
func NALHeader(refIdc, typ int) byte { return byte(refIdc&3)<<5 | byte(typ&31) }

// NAL returns a NAL unit (header and escaped payload) without start code.
func NAL(refIdc, typ int, rbsp []byte) []byte {
	return AppendEscaped([]byte{NALHeader(refIdc, typ)}, rbsp)
}

// AppendAnnexB appends a start code and the NAL unit.
func AppendAnnexB(dst, nal []byte) []byte {
	dst = append(dst, StartCode...)
	return append(dst, nal...)
}

// SplitAnnexB returns the NAL units of an Annex B byte stream.
func SplitAnnexB(b []byte) [][]byte {
	var out [][]byte
	start := -1
	i := 0
	for i+2 < len(b) {
		if b[i] == 0 && b[i+1] == 0 && b[i+2] == 1 {
			if start >= 0 {
				end := i
				for end > start && b[end-1] == 0 {
					end--
				}
				out = append(out, b[start:end])
			}
			i += 3
			start = i
			continue
		}
		i++
	}
	if start >= 0 && start < len(b) {
		out = append(out, b[start:])
	}
	return out
}
