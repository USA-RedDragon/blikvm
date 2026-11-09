package h264

// cabacEncoder is the arithmetic encoding engine of 9.3.4.
type cabacEncoder struct {
	w           *BitWriter
	low         uint32
	rng         uint32
	outstanding int
	first       bool
	ctx         map[int]*cabacCtx
}

type cabacCtx struct {
	state uint8
	mps   uint8
}

// rangeTabLPS is Table 9-44, indexed by pStateIdx and qCodIRangeIdx.
var rangeTabLPS = [64][4]uint8{ //nolint:gochecknoglobals // lookup table from the standard
	{128, 176, 208, 240}, {128, 167, 197, 227}, {128, 158, 187, 216}, {123, 150, 178, 205},
	{116, 142, 169, 195}, {111, 135, 160, 185}, {105, 128, 152, 175}, {100, 122, 144, 166},
	{95, 116, 137, 158}, {90, 110, 130, 150}, {85, 104, 123, 142}, {81, 99, 117, 135},
	{77, 94, 111, 128}, {73, 89, 105, 122}, {69, 85, 100, 116}, {66, 80, 95, 110},
	{62, 76, 90, 104}, {59, 72, 86, 99}, {56, 69, 81, 94}, {53, 65, 77, 89},
	{51, 62, 73, 85}, {48, 59, 69, 80}, {46, 56, 66, 76}, {43, 53, 63, 72},
	{41, 50, 59, 69}, {39, 48, 56, 65}, {37, 45, 54, 62}, {35, 43, 51, 59},
	{33, 41, 48, 56}, {32, 39, 46, 53}, {30, 37, 43, 50}, {29, 35, 41, 48},
	{27, 33, 39, 45}, {26, 31, 37, 43}, {24, 30, 35, 41}, {23, 28, 33, 39},
	{22, 27, 32, 37}, {21, 26, 30, 35}, {20, 24, 29, 33}, {19, 23, 27, 31},
	{18, 22, 26, 30}, {17, 21, 25, 28}, {16, 20, 23, 27}, {15, 19, 22, 25},
	{14, 18, 21, 24}, {14, 17, 20, 23}, {13, 16, 19, 22}, {12, 15, 18, 21},
	{12, 14, 17, 20}, {11, 14, 16, 19}, {11, 13, 15, 18}, {10, 12, 15, 17},
	{10, 12, 14, 16}, {9, 11, 13, 15}, {9, 11, 12, 14}, {8, 10, 12, 14},
	{8, 9, 11, 13}, {7, 9, 11, 12}, {7, 9, 10, 12}, {7, 8, 10, 11},
	{6, 8, 9, 11}, {6, 7, 9, 10}, {6, 7, 8, 9}, {2, 2, 2, 2},
}

// transIdxLPS is Table 9-45; transIdxMPS is min(pStateIdx+1, 62).
var transIdxLPS = [64]uint8{ //nolint:gochecknoglobals // lookup table from the standard
	0, 0, 1, 2, 2, 4, 4, 5, 6, 7, 8, 9, 9, 11, 11, 12,
	13, 13, 15, 15, 16, 16, 18, 18, 19, 19, 21, 21, 22, 22, 23, 24,
	24, 25, 26, 26, 27, 27, 28, 29, 29, 30, 30, 30, 31, 32, 32, 33,
	33, 33, 34, 34, 35, 35, 35, 36, 36, 36, 37, 37, 37, 38, 38, 63,
}

// Context indices used by the slice data writer.
const (
	ctxMBTypeI      = 3
	ctxMBSkipP      = 11
	ctxMBTypePrefix = 14
	ctxMBTypeSuffix = 17
)

type mn struct{ m, n int }

// cabacInitI holds (m, n) for ctxIdx 0 to 10 (Table 9-12), which apply to
// every slice type.
var cabacInitI = [11]mn{ //nolint:gochecknoglobals // lookup table from the standard
	{20, -15}, {2, 54}, {3, 74}, {20, -15}, {2, 54}, {3, 74},
	{-28, 127}, {-23, 104}, {-6, 53}, {-1, 54}, {7, 51},
}

// cabacInitP holds (m, n) for ctxIdx 11 to 23 per cabac_init_idc
// (Table 9-13).
var cabacInitP = [3][13]mn{ //nolint:gochecknoglobals // lookup table from the standard
	{{23, 33}, {23, 2}, {21, 0}, {1, 9}, {0, 49}, {-37, 118}, {5, 57}, {-13, 78}, {-11, 65}, {1, 62}, {12, 49}, {-4, 73}, {17, 50}},
	{{22, 25}, {34, 0}, {16, 0}, {-2, 9}, {4, 41}, {-29, 118}, {2, 65}, {-6, 71}, {-13, 79}, {5, 52}, {9, 50}, {-3, 70}, {10, 54}},
	{{29, 16}, {25, 0}, {14, 0}, {-10, 51}, {-3, 62}, {-27, 99}, {26, 16}, {-4, 85}, {-24, 102}, {5, 57}, {6, 57}, {-17, 73}, {14, 57}},
}

func clip3(lo, hi, v int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func initCtx(m, n, qp int) *cabacCtx {
	pre := clip3(1, 126, ((m*clip3(0, 51, qp))>>4)+n)
	if pre <= 63 {
		return &cabacCtx{state: uint8(63 - pre), mps: 0} //nolint:gosec // pre is in [1,63] here
	}
	return &cabacCtx{state: uint8(pre - 64), mps: 1} //nolint:gosec // pre is in [64,126] here
}

// newCabac initializes the context variables (9.3.1.1) used by this
// package for a slice and the encoding engine (9.3.4.1).
func newCabac(w *BitWriter, idr bool, initIdc, qp int) *cabacEncoder {
	e := &cabacEncoder{w: w, ctx: map[int]*cabacCtx{}}
	for i, v := range cabacInitI {
		e.ctx[i] = initCtx(v.m, v.n, qp)
	}
	if !idr {
		for i, v := range cabacInitP[initIdc] {
			e.ctx[11+i] = initCtx(v.m, v.n, qp)
		}
	}
	e.initEngine()
	return e
}

func (e *cabacEncoder) initEngine() {
	e.low, e.rng, e.outstanding, e.first = 0, 510, 0, true
}

func (e *cabacEncoder) putBit(b uint32) {
	if e.first {
		e.first = false
	} else {
		e.w.Bit(uint(b))
	}
	for ; e.outstanding > 0; e.outstanding-- {
		e.w.Bit(uint(1 - b))
	}
}

func (e *cabacEncoder) renorm() {
	for e.rng < 256 {
		switch {
		case e.low < 256:
			e.putBit(0)
		case e.low >= 512:
			e.low -= 512
			e.putBit(1)
		default:
			e.low -= 256
			e.outstanding++
		}
		e.rng <<= 1
		e.low <<= 1
	}
}

// decision is EncodeDecision (9.3.4.2).
func (e *cabacEncoder) decision(ctxIdx int, bin uint8) {
	c := e.ctx[ctxIdx]
	lps := uint32(rangeTabLPS[c.state][(e.rng>>6)&3])
	e.rng -= lps
	if bin != c.mps {
		e.low += e.rng
		e.rng = lps
		if c.state == 0 {
			c.mps = 1 - c.mps
		}
		c.state = transIdxLPS[c.state]
	} else if c.state < 62 {
		c.state++
	}
	e.renorm()
}

// terminate is EncodeTerminate (9.3.4.5). For bin 1 it flushes; the last
// bit written by the flush is the rbsp_stop_one_bit at the end of a slice.
func (e *cabacEncoder) terminate(bin uint8) {
	e.rng -= 2
	if bin != 0 {
		e.low += e.rng
		e.flush()
	} else {
		e.renorm()
	}
}

func (e *cabacEncoder) flush() {
	e.rng = 2
	e.renorm()
	e.putBit((e.low >> 9) & 1)
	e.w.Bits(uint64(((e.low>>7)&3)|1), 2)
}
