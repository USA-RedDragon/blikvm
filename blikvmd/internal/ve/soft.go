package ve

import (
	"bytes"
	"errors"
	"image"
	"image/jpeg"
	"time"

	"github.com/USA-RedDragon/blikvm/blikvmd/internal/h264"
)

// Soft is a software engine with the pass and reference rules of the
// kernel ABI. It decodes JPEG with the standard library and codes every
// changed macroblock as I_PCM and every other one as P_Skip, so its output
// is an exact copy of the input at a very high bit rate. QP, Wide and
// cabac_init_idc only go into the CABAC context initialization; the
// headers come from the caller as with the kernel.
type Soft struct {
	cfg      Config
	params   h264.Params
	surfaces []*h264.Picture
	ref      *h264.Picture
	refPass  uint32
	passes   map[uint32]*h264.Picture
	order    []uint32
	next     uint32
	// MaxPasses is the number of kept passes; 0 means 2 as on the H616.
	MaxPasses int
	// Calls counts Decode and Encode calls, for tests.
	Decodes, Encodes int
}

// NewSoft returns a software engine.
func NewSoft() *Soft { return &Soft{} }

// Info implements Engine.
func (s *Soft) Info() Info {
	return Info{Name: "soft", CABAC: true, MinWidth: 16, MinHeight: 16, MaxWidth: 4096, MaxHeight: 4096,
		MaxJPEGBytes: 16 << 20, MaxPasses: s.maxPasses(), Lossless: true}
}

func (s *Soft) maxPasses() int {
	if s.MaxPasses > 0 {
		return s.MaxPasses
	}
	return 2
}

// Configure implements Engine.
func (s *Soft) Configure(c Config) (Layout, error) {
	s.surfaces = nil
	if c.Width < 16 || c.Height < 16 || c.Width > 4096 || c.Height > 4096 || c.Width%2 != 0 || c.Height%2 != 0 ||
		c.Surfaces < 1 || c.Surfaces > MaxSurfaces {
		return Layout{}, &Error{Op: "configure", Status: StatusInvalid}
	}
	entropy := h264.CAVLC
	if c.CABAC {
		entropy = h264.CABAC
	}
	s.cfg = c
	s.params = h264.Params{Width: c.Width, Height: c.Height, Entropy: entropy}
	w, h := s.params.CodedWidth(), s.params.CodedHeight()
	s.surfaces = make([]*h264.Picture, c.Surfaces)
	for i := range s.surfaces {
		s.surfaces[i] = h264.NewPicture(w, h)
	}
	s.ref, s.refPass, s.passes, s.order, s.next = nil, 0, map[uint32]*h264.Picture{}, nil, 0
	stream := w*h*3/2 + w*h/256*8 + 4096
	return Layout{LumaStride: w, LumaRows: h, ChromaStride: w, ChromaOffset: w * h, SurfaceBytes: w * h * 3 / 2, StreamBytes: stream}, nil
}

// Decode implements Engine.
func (s *Soft) Decode(data []byte, surface int) (DecodeResult, error) {
	s.Decodes++
	if s.surfaces == nil {
		return DecodeResult{}, &Error{Op: "decode", Status: StatusNotConfigured}
	}
	if surface < 0 || surface >= len(s.surfaces) || len(data) == 0 {
		return DecodeResult{}, &Error{Op: "decode", Status: StatusInvalid}
	}
	start := time.Now()
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return DecodeResult{}, &Error{Op: "decode", Status: StatusJPEGBad, Err: err}
	}
	res := DecodeResult{Width: cfg.Width, Height: cfg.Height}
	if cfg.Width != s.cfg.Width || cfg.Height != s.cfg.Height {
		return res, &Error{Op: "decode", Status: StatusJPEGSize}
	}
	img, err := jpeg.Decode(bytes.NewReader(data))
	if err != nil {
		return res, &Error{Op: "decode", Status: StatusJPEGBad, Err: err}
	}
	yc, ok := img.(*image.YCbCr)
	if !ok {
		return res, &Error{Op: "decode", Status: StatusJPEGUnsupported, Err: errors.New("not YCbCr")}
	}
	ToPicture(yc, s.surfaces[surface])
	res.HWTime = time.Since(start)
	return res, nil
}

// ToPicture converts a decoded JPEG to 4:2:0 in pic, averaging chroma
// down to 4:2:0 and repeating the last row and column into the padding.
func ToPicture(img *image.YCbCr, pic *h264.Picture) {
	b := img.Rect
	w, h := b.Dx(), b.Dy()
	for y := 0; y < pic.Height; y++ {
		sy := min(y, h-1)
		row := pic.Y[y*pic.Width:]
		for x := 0; x < pic.Width; x++ {
			row[x] = img.Y[img.YOffset(b.Min.X+min(x, w-1), b.Min.Y+sy)]
		}
	}
	cw, ch := pic.Width/2, pic.Height/2
	for y := 0; y < ch; y++ {
		for x := 0; x < cw; x++ {
			var cb, cr int
			for dy := 0; dy < 2; dy++ {
				for dx := 0; dx < 2; dx++ {
					px := b.Min.X + min(2*x+dx, w-1)
					py := b.Min.Y + min(2*y+dy, h-1)
					o := img.COffset(px, py)
					cb += int(img.Cb[o])
					cr += int(img.Cr[o])
				}
			}
			pic.Cb[y*cw+x] = byte((cb + 2) / 4)
			pic.Cr[y*cw+x] = byte((cr + 2) / 4)
		}
	}
}

func clonePicture(p *h264.Picture) *h264.Picture {
	return &h264.Picture{Width: p.Width, Height: p.Height, Y: bytes.Clone(p.Y), Cb: bytes.Clone(p.Cb), Cr: bytes.Clone(p.Cr)}
}

// Encode implements Engine.
func (s *Soft) Encode(r *EncodeRequest) (EncodeResult, error) {
	s.Encodes++
	start := time.Now()
	if s.surfaces == nil {
		return EncodeResult{}, &Error{Op: "encode", Status: StatusNotConfigured}
	}
	if r.Surface < 0 || r.Surface >= len(s.surfaces) || r.QP < 0 || r.QP > 51 || r.CABACInitIDC < 0 || r.CABACInitIDC > 2 ||
		r.DeblockIDC < 0 || r.DeblockIDC > 2 || r.Alpha < -6 || r.Alpha > 6 || r.Beta < -6 || r.Beta > 6 {
		return EncodeResult{}, &Error{Op: "encode", Status: StatusInvalid}
	}
	if err := validUnits(r.Units, r.Key); err != nil {
		return EncodeResult{}, err
	}
	ref := s.ref
	commit := r.ReferencePass != 0 && r.ReferencePass != s.refPass
	if commit {
		p, ok := s.passes[r.ReferencePass]
		if !ok {
			return EncodeResult{}, &Error{Op: "encode", Status: StatusNoPass}
		}
		ref = p
	}
	if !r.Key && ref == nil {
		return EncodeResult{}, &Error{Op: "encode", Status: StatusNoReference}
	}
	pic := s.surfaces[r.Surface]
	var coded []bool
	if !r.Key {
		coded = make([]bool, s.params.MBs())
		mbw := s.params.MBWidth()
		for i := range coded {
			coded[i] = !h264.SameMB(pic, ref, i%mbw, i/mbw)
		}
	}
	params := s.params
	params.CABACInitIDC = r.CABACInitIDC
	out := r.Stream[:0]
	for i, u := range r.Units {
		var w h264.BitWriter
		w.Append(u.Data[1:], u.Bits-8)
		if i == len(r.Units)-1 {
			if err := params.WriteSliceData(&w, r.Key, r.QP, pic, coded); err != nil {
				return EncodeResult{}, &Error{Op: "encode", Status: StatusInvalid, Err: err}
			}
		}
		out = append(out, h264.StartCode...)
		out = append(out, u.Data[0])
		out = h264.AppendEscaped(out, w.Bytes())
	}
	if len(out) > cap(r.Stream) || len(r.Stream[:cap(r.Stream)]) < len(out) {
		return EncodeResult{}, &Error{Op: "encode", Status: StatusStreamFull}
	}
	if commit {
		s.ref, s.refPass = ref, r.ReferencePass
		s.passes, s.order = map[uint32]*h264.Picture{}, nil
	}
	s.next++
	s.passes[s.next] = clonePicture(pic)
	s.order = append(s.order, s.next)
	if len(s.order) > s.maxPasses() {
		delete(s.passes, s.order[0])
		s.order = s.order[1:]
	}
	return EncodeResult{PassID: s.next, Stream: out, HWTime: time.Since(start)}, nil
}

// Close implements Engine.
func (s *Soft) Close() error { s.surfaces = nil; return nil }
