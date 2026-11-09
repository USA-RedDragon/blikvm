package h264

// Slice types (Table 7-6). The values 5 to 9 state that every slice of the
// picture has the same type.
const (
	sliceTypeP = 5
	sliceTypeI = 7
)

// SliceHeader holds the per-picture slice header fields.
type SliceHeader struct {
	// IDR marks an IDR picture (an I slice in a NAL unit of type 5).
	// Otherwise the slice is a P slice.
	IDR bool
	// FrameNum is frame_num. It is 0 for IDR pictures and increases by
	// one per picture modulo MaxFrameNum.
	FrameNum uint32
	// IDRPicID is idr_pic_id. Two IDR pictures in a row must differ.
	IDRPicID uint32
	// QP is the slice QP, 0 to 51.
	QP int
}

// NALType returns the NAL unit type of the slice.
func (h *SliceHeader) NALType() int {
	if h.IDR {
		return NALIDR
	}
	return NALSlice
}

// NALRefIdc is nal_ref_idc of every slice: all pictures are references.
const NALRefIdc = 2

// WriteSliceHeader writes slice_header() (7.3.3) for p. It stops before
// slice_data(), so for CABAC the cabac_alignment_one_bit bits are not
// included.
func (p *Params) WriteSliceHeader(w *BitWriter, h SliceHeader) {
	w.UE(0)
	if h.IDR {
		w.UE(sliceTypeI)
	} else {
		w.UE(sliceTypeP)
	}
	w.UE(0)
	w.Bits(uint64(h.FrameNum%MaxFrameNum), Log2MaxFrameNum)
	if h.IDR {
		w.UE(h.IDRPicID)
	}
	if !h.IDR {
		w.Flag(false)
		w.Flag(false)
	}
	if h.IDR {
		w.Flag(false)
		w.Flag(false)
	} else {
		w.Flag(false)
	}
	if p.Entropy == CABAC && !h.IDR {
		w.UE(uint32(p.CABACInitIDC)) //nolint:gosec // Validate keeps it in [0,2]
	}
	w.SE(int32(h.QP - 26)) //nolint:gosec // QP is in [0,51]
	if p.DisableDeblocking {
		w.UE(1)
	} else {
		w.UE(0)
		w.SE(int32(p.DeblockAlpha)) //nolint:gosec // Validate keeps it in [-6,6]
		w.SE(int32(p.DeblockBeta))  //nolint:gosec // Validate keeps it in [-6,6]
	}
}

// SliceHeaderBits returns the slice header as bytes and its length in bits.
func (p *Params) SliceHeaderBits(h SliceHeader) ([]byte, int) {
	var w BitWriter
	p.WriteSliceHeader(&w, h)
	return w.Bytes(), w.Len()
}
