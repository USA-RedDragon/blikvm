package h264

import (
	"bytes"
	"fmt"
	"math"
	"math/rand"
	"strings"
	"testing"

	"github.com/USA-RedDragon/blikvm/blikvmd/internal/h264/h264test"
)

func bitString(w *BitWriter) string {
	var sb strings.Builder
	for i := 0; i < w.Len(); i++ {
		sb.WriteByte('0' + w.Bytes()[i/8]>>(7-i%8)&1)
	}
	return sb.String()
}

func TestExpGolomb(t *testing.T) {
	ue := map[uint32]string{0: "1", 1: "010", 2: "011", 3: "00100", 6: "00111", 7: "0001000", 254: "000000011111111"}
	for v, want := range ue {
		var w BitWriter
		w.UE(v)
		if got := bitString(&w); got != want {
			t.Errorf("ue(%d) = %s, want %s", v, got, want)
		}
	}
	se := map[int32]string{0: "1", 1: "010", -1: "011", 2: "00100", -2: "00101", 3: "00110"}
	for v, want := range se {
		var w BitWriter
		w.SE(v)
		if got := bitString(&w); got != want {
			t.Errorf("se(%d) = %s, want %s", v, got, want)
		}
	}
	var w BitWriter
	w.UE(1<<32 - 2)
	if w.Len() != 63 {
		t.Fatalf("ue(2^32-2) has %d bits", w.Len())
	}
	extremes := map[int32]string{
		math.MaxInt32: strings.Repeat("0", 31) + strings.Repeat("1", 31) + "0",
		math.MinInt32: strings.Repeat("0", 32) + "1" + strings.Repeat("0", 31) + "1",
	}
	for v, want := range extremes {
		var w BitWriter
		w.SE(v)
		if got := bitString(&w); got != want {
			t.Errorf("se(%d) = %s, want %s", v, got, want)
		}
	}
}

func TestBitWriterAppend(t *testing.T) {
	var a BitWriter
	a.Bits(0b101, 3)
	a.Bits(0xabcd, 16)
	for _, pre := range []int{0, 3, 8} {
		var w BitWriter
		w.Bits(0, pre)
		w.Append(a.Bytes(), a.Len())
		if got, want := bitString(&w), strings.Repeat("0", pre)+bitString(&a); got != want {
			t.Errorf("prefix %d: %s, want %s", pre, got, want)
		}
	}
}

func TestEscape(t *testing.T) {
	cases := []struct{ in, out []byte }{
		{[]byte{0, 0, 0}, []byte{0, 0, 3, 0, 3}},
		{[]byte{0, 0, 1}, []byte{0, 0, 3, 1}},
		{[]byte{0, 0, 4}, []byte{0, 0, 4}},
		{[]byte{0, 0, 3, 0, 0, 2}, []byte{0, 0, 3, 3, 0, 0, 3, 2}},
		{[]byte{1, 0, 0, 0, 0, 0}, []byte{1, 0, 0, 3, 0, 0, 3, 0, 3}},
		{[]byte{0x80}, []byte{0x80}},
	}
	for _, c := range cases {
		got := AppendEscaped(nil, c.in)
		if !bytes.Equal(got, c.out) {
			t.Errorf("escape % x = % x, want % x", c.in, got, c.out)
		}
		if c.in[len(c.in)-1] != 0 && !bytes.Equal(Unescape(got), c.in) {
			t.Errorf("unescape % x = % x", got, Unescape(got))
		}
	}
	r := rand.New(rand.NewSource(1))
	for i := 0; i < 200; i++ {
		b := make([]byte, 64)
		for j := range b {
			if r.Intn(2) == 0 {
				b[j] = byte(r.Intn(4))
			}
		}
		b[63] = 0x80
		e := AppendEscaped(nil, b)
		for j := 0; j+2 < len(e); j++ {
			if e[j] == 0 && e[j+1] == 0 && e[j+2] <= 2 {
				t.Fatalf("start code emulation in % x", e)
			}
		}
		if !bytes.Equal(Unescape(e), b) {
			t.Fatal("round trip failed")
		}
	}
}

func TestLevelAndCodec(t *testing.T) {
	cases := []struct {
		w, h, fps, br int
		e             Entropy
		level         int
		codec         string
	}{
		{1920, 1080, 30, 8_000_000, CABAC, 40, "avc1.4D0028"},
		{1920, 1080, 30, 20_000_000, CABAC, 40, "avc1.4D0028"},
		{1920, 1080, 30, 50_000_000, CABAC, 41, "avc1.4D0029"},
		{1920, 1080, 60, 8_000_000, CAVLC, 42, "avc1.42E02A"},
		{1280, 720, 30, 4_000_000, CAVLC, 31, "avc1.42E01F"},
		{640, 480, 30, 2_000_000, CABAC, 30, "avc1.4D001E"},
		{3840, 2160, 30, 20_000_000, CABAC, 51, "avc1.4D0033"},
	}
	for _, c := range cases {
		p := Params{Width: c.w, Height: c.h, FPS: c.fps, BitRate: c.br, Entropy: c.e}
		if got := p.LevelIdc(); got != c.level {
			t.Errorf("%dx%d@%d %d: level %d, want %d", c.w, c.h, c.fps, c.br, got, c.level)
		}
		if got := p.Codec(); got != c.codec {
			t.Errorf("%dx%d: codec %s, want %s", c.w, c.h, got, c.codec)
		}
	}
	p := Params{Width: 1920, Height: 1080, Entropy: CABAC}
	if p.ProfileLevelID() != "4d001f" {
		t.Fatal(p.ProfileLevelID())
	}
	for _, bad := range []Params{{Width: 0, Height: 2}, {Width: 3, Height: 2}, {Width: 16, Height: 16, Level: 7}, {Width: 16, Height: 16, CABACInitIDC: 3}} {
		if bad.Validate() == nil {
			t.Errorf("%+v accepted", bad)
		}
	}
}

func TestAVCC(t *testing.T) {
	p := Params{Width: 1920, Height: 1080, FPS: 30, Entropy: CABAC, BitRate: 8_000_000}
	sps, pps := p.SPSNAL(), p.PPSNAL()
	a := AVCC(sps, pps)
	if a[0] != 1 || a[1] != 77 || a[2] != 0 || a[3] != 40 || a[4] != 0xff || a[5] != 0xe1 {
		t.Fatalf("avcC header % x", a[:6])
	}
	n := int(a[6])<<8 | int(a[7])
	if !bytes.Equal(a[8:8+n], sps) || a[8+n] != 1 {
		t.Fatal("avcC SPS")
	}
	m := int(a[9+n])<<8 | int(a[10+n])
	if !bytes.Equal(a[11+n:], pps) || m != len(pps) {
		t.Fatal("avcC PPS")
	}
}

func TestSplitAnnexB(t *testing.T) {
	var s []byte
	s = AppendAnnexB(s, []byte{0x67, 1, 2})
	s = append(s, 0, 0, 1, 0x68, 3)
	s = AppendAnnexB(s, []byte{0x65, 0, 0, 3, 1})
	got := SplitAnnexB(s)
	want := [][]byte{{0x67, 1, 2}, {0x68, 3}, {0x65, 0, 0, 3, 1}}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("%v", got)
	}
}

func randomPicture(r *rand.Rand, w, h int) *Picture {
	p := NewPicture(w, h)
	r.Read(p.Y)
	r.Read(p.Cb)
	r.Read(p.Cr)
	return p
}

func changeMBs(r *rand.Rand, src *Picture, mbw int, mbs []int) *Picture {
	p := &Picture{Width: src.Width, Height: src.Height, Y: bytes.Clone(src.Y), Cb: bytes.Clone(src.Cb), Cr: bytes.Clone(src.Cr)}
	for _, i := range mbs {
		mx, my := i%mbw, i/mbw
		for y := 0; y < 16; y++ {
			r.Read(p.Y[(my*16+y)*p.Width+mx*16:][:16])
		}
		for y := 0; y < 8; y++ {
			r.Read(p.Cb[(my*8+y)*p.Width/2+mx*8:][:8])
			r.Read(p.Cr[(my*8+y)*p.Width/2+mx*8:][:8])
		}
	}
	return p
}

type step struct {
	idr    bool
	qp     int
	change []int
	all    bool
}

// buildStream encodes a sequence of pictures and returns the stream and
// the pictures a decoder must output.
func buildStream(t *testing.T, p *Params, steps []step, seed int64) ([]byte, []*Picture) {
	t.Helper()
	r := rand.New(rand.NewSource(seed))
	var out []byte
	want := make([]*Picture, 0, len(steps))
	var ref *Picture
	frameNum := uint32(0)
	idrID := uint32(0)
	first := true
	for _, s := range steps {
		var pic *Picture
		var coded []bool
		switch {
		case s.idr || s.all:
			pic = randomPicture(r, p.CodedWidth(), p.CodedHeight())
		case len(s.change) > 0:
			pic = changeMBs(r, ref, p.MBWidth(), s.change)
			coded = make([]bool, p.MBs())
			for _, i := range s.change {
				coded[i] = true
			}
		default:
			pic = ref
			coded = make([]bool, p.MBs())
		}
		if s.idr {
			if !first {
				idrID ^= 1
			}
			frameNum = 0
			out = AppendAnnexB(out, p.SPSNAL())
			out = AppendAnnexB(out, p.PPSNAL())
		} else {
			frameNum = (frameNum + 1) % MaxFrameNum
		}
		first = false
		h := SliceHeader{IDR: s.idr, FrameNum: frameNum, IDRPicID: idrID, QP: s.qp}
		var w BitWriter
		p.WriteSliceHeader(&w, h)
		if err := p.WriteSliceData(&w, s.idr, s.qp, pic, coded); err != nil {
			t.Fatal(err)
		}
		out = AppendAnnexB(out, NAL(NALRefIdc, h.NALType(), w.Bytes()))
		ref = pic
		want = append(want, pic)
	}
	return out, want
}

func crop(p *Picture, w, h int) h264test.Frame {
	var f h264test.Frame
	for y := 0; y < h; y++ {
		f.Y = append(f.Y, p.Y[y*p.Width:y*p.Width+w]...)
	}
	for _, pl := range []struct {
		src []byte
		dst *[]byte
	}{{p.Cb, &f.Cb}, {p.Cr, &f.Cr}} {
		for y := 0; y < h/2; y++ {
			*pl.dst = append(*pl.dst, pl.src[y*p.Width/2:y*p.Width/2+w/2]...)
		}
	}
	return f
}

func checkDecode(t *testing.T, p *Params, steps []step) []byte {
	t.Helper()
	stream, want := buildStream(t, p, steps, 7)
	got := h264test.Decode(t, stream, p.Width, p.Height)
	if len(got) != len(want) {
		t.Fatalf("decoded %d frames, want %d", len(got), len(want))
	}
	for i := range want {
		w := crop(want[i], p.Width, p.Height)
		if !bytes.Equal(got[i].Y, w.Y) || !bytes.Equal(got[i].Cb, w.Cb) || !bytes.Equal(got[i].Cr, w.Cr) {
			t.Fatalf("frame %d differs from the source", i)
		}
	}
	return stream
}

// testSequence returns a fresh copy of the test picture sequence.
func testSequence() []step {
	return []step{
		{idr: true, qp: 26},
		{qp: 24, change: []int{0, 1, 8, 20, 34}},
		{qp: 30},
		{qp: 0, change: []int{34}},
		{qp: 51},
		{qp: 12, change: []int{5, 6, 7, 12, 13, 14, 15}},
		{idr: true, qp: 30},
		{qp: 20, change: []int{2}},
		{idr: true, qp: 10},
		{qp: 26, all: true},
	}
}

// TestDecodeBitExact decodes streams of I_PCM and P_Skip pictures with
// ffmpeg and requires the output to equal the source. 104x72 needs
// cropping on both axes (coded 112x80).
func TestDecodeBitExact(t *testing.T) {
	seq := testSequence()
	seq[len(seq)-1].change = nil
	seq[len(seq)-1].all = false
	all := make([]int, 7*5)
	for i := range all {
		all[i] = i
	}
	seq = append(seq, step{qp: 26, change: all})
	for _, e := range []Entropy{CAVLC, CABAC} {
		for idc := 0; idc < 3; idc++ {
			if e == CAVLC && idc > 0 {
				continue
			}
			for _, deblock := range []bool{false, true} {
				t.Run(fmt.Sprintf("%v/idc%d/nodeblock=%v", e, idc, deblock), func(t *testing.T) {
					p := &Params{Width: 104, Height: 72, FPS: 30, Entropy: e, CABACInitIDC: idc, DisableDeblocking: deblock}
					if deblock {
						seq[2].qp = 51
					} else {
						seq[2].qp = 30
					}
					if err := p.Validate(); err != nil {
						t.Fatal(err)
					}
					checkDecode(t, p, seq)
				})
			}
		}
	}
}

func TestDecode1080(t *testing.T) {
	if testing.Short() {
		t.Skip("short")
	}
	for _, e := range []Entropy{CAVLC, CABAC} {
		p := &Params{Width: 1920, Height: 1080, FPS: 30, Entropy: e, BitRate: 8_000_000}
		checkDecode(t, p, []step{{idr: true, qp: 30}, {qp: 27}, {qp: 24, change: []int{0, 119, 120, 8159}}, {qp: 21}})
	}
}

func traceValue(t *testing.T, trace, name string) []string {
	t.Helper()
	var vals []string
	for _, l := range strings.Split(trace, "\n") {
		f := strings.Fields(l)
		for i, x := range f {
			if x == name && i+2 < len(f) && f[len(f)-2] == "=" {
				vals = append(vals, f[len(f)-1])
				break
			}
		}
	}
	return vals
}

// TestHeaderFields checks syntax element values as ffmpeg's
// trace_headers filter parses them, and the stream properties ffprobe
// reports.
func TestHeaderFields(t *testing.T) {
	p := &Params{Width: 104, Height: 72, FPS: 30, Entropy: CABAC, CABACInitIDC: 2, BitRate: 1_000_000, DeblockAlpha: -2, DeblockBeta: 1}
	stream, _ := buildStream(t, p, testSequence(), 3)
	trace := h264test.TraceHeaders(t, stream)
	want := map[string]string{
		"profile_idc": "77", "level_idc": "20", "log2_max_frame_num_minus4": "12", "pic_order_cnt_type": "2",
		"max_num_ref_frames": "1", "pic_width_in_mbs_minus1": "6", "pic_height_in_map_units_minus1": "4",
		"frame_crop_right_offset": "4", "frame_crop_bottom_offset": "4", "video_full_range_flag": "1",
		"colour_primaries": "1", "transfer_characteristics": "13", "matrix_coefficients": "6",
		"max_num_reorder_frames": "0", "max_dec_frame_buffering": "1", "time_scale": "60",
		"entropy_coding_mode_flag": "1", "deblocking_filter_control_present_flag": "1",
		"aspect_ratio_idc": "1", "fixed_frame_rate_flag": "0",
	}
	for k, v := range want {
		got := traceValue(t, trace, k)
		if len(got) == 0 || got[0] != v {
			t.Errorf("%s = %v, want %s", k, got, v)
		}
	}
	checks := map[string][]string{
		"frame_num":              {"0", "1", "2", "3", "4", "5", "0", "1", "0", "1"},
		"idr_pic_id":             {"0", "1", "0"},
		"slice_qp_delta":         {"0", "-2", "4", "-26", "25", "-14", "4", "-6", "-16", "0"},
		"cabac_init_idc":         {"2", "2", "2", "2", "2", "2", "2"},
		"slice_type":             {"7", "5", "5", "5", "5", "5", "7", "5", "7", "5"},
		"slice_beta_offset_div2": {"1", "1", "1", "1", "1", "1", "1", "1", "1", "1"},
	}
	for k, v := range checks {
		if got := traceValue(t, trace, k); strings.Join(got, ",") != strings.Join(v, ",") {
			t.Errorf("%s = %v, want %v", k, got, v)
		}
	}
	info := h264test.Probe(t, stream)
	for k, v := range map[string]string{
		"profile": "Main", "width": "104", "height": "72",
		"color_range": "pc", "color_space": "smpte170m", "color_transfer": "iec61966-2-1", "color_primaries": "bt709",
		"has_b_frames": "0", "level": "20",
	} {
		if info[k] != v {
			t.Errorf("ffprobe %s = %q, want %q", k, info[k], v)
		}
	}
	p.Entropy = CAVLC
	stream, _ = buildStream(t, p, testSequence()[:3], 3)
	if got := h264test.Probe(t, stream)["profile"]; got != "Constrained Baseline" {
		t.Errorf("CAVLC profile %q", got)
	}
}

// TestSkipPictureSize checks that an all-skip P picture of 1080p is a
// few bytes in both entropy modes.
func TestSkipPictureSize(t *testing.T) {
	for _, e := range []Entropy{CAVLC, CABAC} {
		p := &Params{Width: 1920, Height: 1080, Entropy: e}
		var w BitWriter
		p.WriteSliceHeader(&w, SliceHeader{FrameNum: 9, QP: 20})
		if err := p.WriteSliceData(&w, false, 20, nil, make([]bool, p.MBs())); err != nil {
			t.Fatal(err)
		}
		if n := len(w.Bytes()); n > 64 {
			t.Errorf("%v skip picture is %d bytes", e, n)
		}
	}
}
