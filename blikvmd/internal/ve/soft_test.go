package ve

import (
	"bytes"
	"errors"
	"image"
	"image/jpeg"
	"math"
	"testing"

	"github.com/USA-RedDragon/blikvm/blikvmd/internal/h264"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/h264/h264test"
)

func units(p *h264.Params, h h264.SliceHeader, params bool) []Unit {
	var us []Unit
	if params {
		for _, n := range []struct {
			t int
			b []byte
		}{{h264.NALSPS, p.SPS()}, {h264.NALPPS, p.PPS()}} {
			us = append(us, Unit{Data: append([]byte{h264.NALHeader(3, n.t)}, n.b...), Bits: 8 + 8*len(n.b)})
		}
	}
	b, bits := p.SliceHeaderBits(h)
	return append(us, Unit{Data: append([]byte{h264.NALHeader(h264.NALRefIdc, h.NALType())}, b...), Bits: 8 + bits})
}

func expect(t *testing.T, img []byte, w, h int) h264test.Frame {
	t.Helper()
	m, err := jpeg.Decode(bytes.NewReader(img))
	if err != nil {
		t.Fatal(err)
	}
	yc, ok := m.(*image.YCbCr)
	if !ok {
		t.Fatalf("decoded %T, want *image.YCbCr", m)
	}
	p := &h264.Params{Width: w, Height: h}
	pic := h264.NewPicture(p.CodedWidth(), p.CodedHeight())
	ToPicture(yc, pic)
	var f h264test.Frame
	for y := 0; y < h; y++ {
		f.Y = append(f.Y, pic.Y[y*pic.Width:][:w]...)
	}
	for y := 0; y < h/2; y++ {
		f.Cb = append(f.Cb, pic.Cb[y*pic.Width/2:][:w/2]...)
		f.Cr = append(f.Cr, pic.Cr[y*pic.Width/2:][:w/2]...)
	}
	return f
}

func TestSoftStreamDecodes(t *testing.T) {
	for _, cabac := range []bool{false, true} {
		w, h := 70, 50
		s := NewSoft()
		lay, err := s.Configure(Config{Width: w, Height: h, CABAC: cabac, Surfaces: 2})
		if err != nil {
			t.Fatal(err)
		}
		e := h264.CAVLC
		if cabac {
			e = h264.CABAC
		}
		p := &h264.Params{Width: w, Height: h, FPS: 30, Entropy: e, DisableDeblocking: true}
		buf := make([]byte, lay.StreamBytes)
		var stream []byte
		var pending uint32
		frames := []int{0, 1, 1, 2, 5, 5}
		want := make([]h264test.Frame, 0, len(frames))
		for i, v := range frames {
			img := h264test.JPEG(t, w, h, v)
			if _, err := s.Decode(img, i%2); err != nil {
				t.Fatal(err)
			}
			hdr := h264.SliceHeader{IDR: i == 0, FrameNum: uint32(i), QP: 20 + i}
			req := &EncodeRequest{Surface: i % 2, Key: i == 0, ReferencePass: pending, QP: hdr.QP, DeblockIDC: 1,
				Units: units(p, hdr, i == 0), Stream: buf}
			res, err := s.Encode(req)
			if err != nil {
				t.Fatal(err)
			}
			if i == 3 {
				req.ReferencePass = 0
				hdr.QP = 40
				req.QP = 40
				req.Units = units(p, hdr, false)
				if res, err = s.Encode(req); err != nil {
					t.Fatal("retry:", err)
				}
			}
			pending = res.PassID
			stream = append(stream, res.Stream...)
			want = append(want, expect(t, img, w, h))
		}
		got := h264test.Decode(t, stream, w, h)
		if len(got) != len(want) {
			t.Fatalf("%d frames", len(got))
		}
		for i := range got {
			if !bytes.Equal(got[i].Y, want[i].Y) || !bytes.Equal(got[i].Cb, want[i].Cb) || !bytes.Equal(got[i].Cr, want[i].Cr) {
				t.Fatalf("cabac=%v frame %d differs", cabac, i)
			}
		}
	}
}

func TestSoftPassRules(t *testing.T) {
	s := NewSoft()
	lay, _ := s.Configure(Config{Width: 32, Height: 32, Surfaces: 1})
	p := &h264.Params{Width: 32, Height: 32, DisableDeblocking: true}
	buf := make([]byte, lay.StreamBytes)
	enc := func(key bool, ref uint32) (uint32, error) {
		r, err := s.Encode(&EncodeRequest{Key: key, ReferencePass: ref, QP: 26, DeblockIDC: 1,
			Units: units(p, h264.SliceHeader{IDR: key}, key), Stream: buf})
		return r.PassID, err
	}
	if _, err := enc(false, 0); !errors.Is(err, ErrNoReference) {
		t.Fatalf("P without reference: %v", err)
	}
	a, err := enc(true, 0)
	if err != nil || a != 1 {
		t.Fatalf("key: %d %v", a, err)
	}
	if _, err := enc(false, 0); !errors.Is(err, ErrNoReference) {
		t.Fatalf("unsent key used as reference: %v", err)
	}
	b, err := enc(false, a)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := enc(false, a); err != nil {
		t.Fatalf("naming the reference again must be a no-op: %v", err)
	}
	c, _ := enc(false, 0)
	if _, err := enc(false, b); !errors.Is(err, ErrNoPass) {
		t.Fatalf("pass beyond max_passes: %v", err)
	}
	if _, err := enc(false, 99); !errors.Is(err, ErrNoPass) {
		t.Fatalf("unknown pass: %v", err)
	}
	if _, err := enc(false, c); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Decode(h264test.JPEG(t, 48, 32, 0), 0); !errors.Is(err, ErrJPEGSize) {
		t.Fatalf("size mismatch: %v", err)
	}
	r, _ := s.Decode(h264test.JPEG(t, 48, 32, 0), 0)
	if r.Width != 48 || r.Height != 32 {
		t.Fatalf("decode reports %dx%d", r.Width, r.Height)
	}
	if _, err := s.Encode(&EncodeRequest{Key: false, QP: 26, Units: units(p, h264.SliceHeader{IDR: true}, false), Stream: buf}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("IDR slice unit on a P frame: %v", err)
	}
	if _, err := s.Encode(&EncodeRequest{Key: true, QP: 26, Units: units(p, h264.SliceHeader{IDR: true}, true), Stream: make([]byte, 10)}); !errors.Is(err, ErrStreamFull) {
		t.Fatalf("small stream: %v", err)
	}
}

func TestOpenDeviceNotSupported(t *testing.T) {
	_, err := OpenDevice("/nonexistent/sun50i-ve")
	if !errors.Is(err, ErrNotSupported) {
		t.Fatalf("%v", err)
	}
}

func TestFieldConversions(t *testing.T) {
	if v, ok := toU32(7); !ok || v != 7 {
		t.Errorf("toU32(7) = %d, %v", v, ok)
	}
	if _, ok := toU32(-1); ok {
		t.Error("toU32(-1) fits")
	}
	if math.MaxInt > math.MaxUint32 {
		big := uint64(math.MaxUint32) + 1
		if _, ok := toU32(int(big)); ok {
			t.Error("toU32(1<<32) fits")
		}
	}
	if v, ok := toI32(-6); !ok || v != -6 {
		t.Errorf("toI32(-6) = %d, %v", v, ok)
	}
	if math.MaxInt > math.MaxInt32 {
		big := int64(math.MaxInt32) + 1
		if _, ok := toI32(int(big)); ok {
			t.Error("toI32(1<<31) fits")
		}
	}
	if got := hwTime(math.MaxInt64 + 1); got != math.MaxInt64 {
		t.Errorf("hwTime saturates at %d", got)
	}
}
