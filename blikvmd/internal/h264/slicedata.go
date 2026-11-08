package h264

import "errors"

// Picture is an 8-bit 4:2:0 picture in planar layout at the coded
// (macroblock-aligned) size. Y has CodedWidth*CodedHeight samples, Cb and
// Cr a quarter of that each.
type Picture struct {
	Width, Height int
	Y, Cb, Cr     []byte
}

// NewPicture allocates a picture of the given coded size.
func NewPicture(w, h int) *Picture {
	return &Picture{Width: w, Height: h, Y: make([]byte, w*h), Cb: make([]byte, w*h/4), Cr: make([]byte, w*h/4)}
}

// SameMB reports whether macroblock (mx, my) is equal in a and b.
func SameMB(a, b *Picture, mx, my int) bool {
	for y := 0; y < 16; y++ {
		o := (my*16+y)*a.Width + mx*16
		if string(a.Y[o:o+16]) != string(b.Y[o:o+16]) {
			return false
		}
	}
	cw := a.Width / 2
	for y := 0; y < 8; y++ {
		o := (my*8+y)*cw + mx*8
		if string(a.Cb[o:o+8]) != string(b.Cb[o:o+8]) || string(a.Cr[o:o+8]) != string(b.Cr[o:o+8]) {
			return false
		}
	}
	return true
}

func writePCM(w *BitWriter, pic *Picture, mx, my int) {
	for y := 0; y < 16; y++ {
		o := (my*16+y)*pic.Width + mx*16
		w.buf = append(w.buf, pic.Y[o:o+16]...)
	}
	cw := pic.Width / 2
	for _, plane := range [][]byte{pic.Cb, pic.Cr} {
		for y := 0; y < 8; y++ {
			o := (my*8+y)*cw + mx*8
			w.buf = append(w.buf, plane[o:o+8]...)
		}
	}
	w.bits += 384 * 8
}

// mb_type values of I_PCM (Table 7-11); in P slices intra types start at 5.
const (
	mbTypeIPCM  = 25
	mbTypePIPCM = 5 + mbTypeIPCM
)

// WriteSliceData writes slice_data() (7.3.4) and the RBSP trailing bits
// for a picture whose macroblocks are either I_PCM or P_Skip. coded[i]
// selects I_PCM for macroblock i in raster order; nil codes every
// macroblock. IDR slices must code every macroblock. qp must be the slice
// QP of the header, because CABAC initializes its contexts from it.
//
// I_PCM carries the samples losslessly. P_Skip copies the reference with
// the predicted motion vector, which is zero because no macroblock in
// these pictures has motion. So the decoded picture equals pic where coded
// is set and the reference elsewhere, as long as the deblocking filter
// leaves the samples alone: disable it, or keep the slice QP below 31, at
// which the edges of I_PCM macroblocks are not filtered.
func (p *Params) WriteSliceData(w *BitWriter, idr bool, qp int, pic *Picture, coded []bool) error {
	n := p.MBs()
	if pic != nil && (pic.Width != p.CodedWidth() || pic.Height != p.CodedHeight()) {
		return errors.New("h264: picture size does not match the parameters")
	}
	if coded != nil && len(coded) != n {
		return errors.New("h264: coded map size does not match the picture")
	}
	isCoded := func(i int) bool { return coded == nil || coded[i] }
	if pic == nil {
		for i := 0; i < n; i++ {
			if isCoded(i) {
				return errors.New("h264: coded macroblocks need a picture")
			}
		}
	}
	if idr {
		for i := 0; i < n; i++ {
			if !isCoded(i) {
				return errors.New("h264: an IDR picture cannot skip macroblocks")
			}
		}
	}
	mbw := p.MBWidth()
	if p.Entropy == CAVLC {
		run := 0
		for i := 0; i < n; i++ {
			if !isCoded(i) {
				run++
				continue
			}
			if !idr {
				w.UE(uint32(run))
				run = 0
				w.UE(mbTypePIPCM)
			} else {
				w.UE(mbTypeIPCM)
			}
			w.AlignZero()
			writePCM(w, pic, i%mbw, i/mbw)
		}
		if run > 0 {
			w.UE(uint32(run))
		}
		w.Trailing()
		return nil
	}
	w.AlignOne()
	e := newCabac(w, idr, p.CABACInitIDC, qp)
	for i := 0; i < n; i++ {
		mx, my := i%mbw, i/mbw
		if !idr {
			inc := 0
			if mx > 0 && isCoded(i-1) {
				inc++
			}
			if my > 0 && isCoded(i-mbw) {
				inc++
			}
			if isCoded(i) {
				e.decision(ctxMBSkipP+inc, 0)
			} else {
				e.decision(ctxMBSkipP+inc, 1)
			}
		}
		if isCoded(i) {
			if idr {
				inc := 0
				if mx > 0 {
					inc++
				}
				if my > 0 {
					inc++
				}
				e.decision(ctxMBTypeI+inc, 1)
			} else {
				e.decision(ctxMBTypePrefix, 1)
				e.decision(ctxMBTypeSuffix, 1)
			}
			e.terminate(1)
			w.AlignZero()
			writePCM(w, pic, mx, my)
			e.initEngine()
		}
		if i == n-1 {
			e.terminate(1)
		} else {
			e.terminate(0)
		}
	}
	w.AlignZero()
	return nil
}
