// Package h264 writes H.264 (ITU-T H.264) bitstream syntax: parameter sets,
// slice headers, NAL units and Annex B byte streams.
package h264

// BitWriter writes bits MSB first.
type BitWriter struct {
	buf  []byte
	bits int
}

// Len returns the number of bits written.
func (w *BitWriter) Len() int { return w.bits }

// Bytes returns the written bytes. A partial last byte is padded with zeros.
func (w *BitWriter) Bytes() []byte { return w.buf }

// Aligned reports whether the writer is at a byte boundary.
func (w *BitWriter) Aligned() bool { return w.bits%8 == 0 }

// Reset empties the writer and keeps its buffer.
func (w *BitWriter) Reset() { w.buf, w.bits = w.buf[:0], 0 }

// Bit writes one bit.
func (w *BitWriter) Bit(b uint) {
	if w.bits%8 == 0 {
		w.buf = append(w.buf, 0)
	}
	if b&1 != 0 {
		w.buf[len(w.buf)-1] |= 0x80 >> (w.bits % 8)
	}
	w.bits++
}

// Flag writes a one-bit flag.
func (w *BitWriter) Flag(f bool) {
	if f {
		w.Bit(1)
	} else {
		w.Bit(0)
	}
}

// Bits writes the n low bits of v, n <= 64.
func (w *BitWriter) Bits(v uint64, n int) {
	for n > 0 && w.bits%8 != 0 {
		n--
		w.Bit(uint(v >> n))
	}
	for n >= 8 {
		n -= 8
		w.buf = append(w.buf, byte(v>>n)) //nolint:gosec // keeps the low 8 bits on purpose
		w.bits += 8
	}
	for n > 0 {
		n--
		w.Bit(uint(v >> n))
	}
}

// Byte writes 8 bits.
func (w *BitWriter) Byte(b byte) { w.Bits(uint64(b), 8) }

// Append writes the first n bits of src, MSB first.
func (w *BitWriter) Append(src []byte, n int) {
	if w.Aligned() {
		full := n / 8
		w.buf = append(w.buf, src[:full]...)
		w.bits += full * 8
		if r := n % 8; r > 0 {
			w.Bits(uint64(src[full]>>(8-r)), r)
		}
		return
	}
	for i := 0; i < n; i++ {
		w.Bit(uint(src[i/8] >> (7 - i%8)))
	}
}

// UE writes an unsigned exp-Golomb code ue(v).
func (w *BitWriter) UE(v uint32) { w.ue(uint64(v)) }

// ue writes codeNum, which is at most 2^32 for se(v) of an int32.
func (w *BitWriter) ue(codeNum uint64) {
	x := codeNum + 1
	n := 0
	for t := x; t > 1; t >>= 1 {
		n++
	}
	w.Bits(0, n)
	w.Bits(x, n+1)
}

// SE writes a signed exp-Golomb code se(v).
func (w *BitWriter) SE(v int32) {
	if v > 0 {
		w.ue(uint64(2*int64(v) - 1))
	} else {
		w.ue(uint64(-2 * int64(v)))
	}
}

// AlignZero writes zero bits up to the next byte boundary.
func (w *BitWriter) AlignZero() {
	for !w.Aligned() {
		w.Bit(0)
	}
}

// AlignOne writes one bits up to the next byte boundary.
func (w *BitWriter) AlignOne() {
	for !w.Aligned() {
		w.Bit(1)
	}
}

// Trailing writes rbsp_trailing_bits(): a stop bit and zero alignment.
func (w *BitWriter) Trailing() {
	w.Bit(1)
	w.AlignZero()
}
