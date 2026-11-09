package h264enc

import (
	"bytes"
	"errors"
	"fmt"
	"time"

	"github.com/USA-RedDragon/blikvm/blikvmd/internal/h264"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/ratectl"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/stream"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/ve"
)

// surfaces is the number of engine surfaces. A frame is decoded into the
// surface that does not hold the last good frame, so a failed decode
// leaves that frame usable for refinement.
const surfaces = 2

// maxFailures closes the engine after this many engine errors in a row.
const maxFailures = 10

// encoder is the state of one run of the hub. Only the hub goroutine uses it.
type encoder struct {
	h       *Hub
	eng     ve.Engine
	info    ve.Info
	params  h264.Params
	cfg     *StreamConfig
	rc      *ratectl.Controller
	w, ht   int
	surface int
	// stale is set when the capture changed since the last successful
	// decode; a frame skipped by the rate control or a failed decode must
	// not hide the change once the capture repeats the same bytes.
	stale bool
	// last is the capture time and read time of the picture in the
	// current surface, for access units encoded again from it.
	lastCapture, lastRead time.Time
	// lastFrame is when the last capture frame came in.
	lastFrame time.Time
	frameNum  uint32
	idrID     uint32
	pending   uint32
	commit    uint32
	buf       []byte
	skipMap   []bool
	retryAt   time.Time
	seq       uint64
	failures  int
	encTime   time.Duration
	encCount  int
}

func (e *encoder) close() {
	if e.eng != nil {
		e.eng.Close()
		e.eng = nil
	}
}

func (e *encoder) fail(err error) {
	e.h.log.Warn("h264 engine error", "err", err)
	e.h.setErr(err)
	e.h.mu.Lock()
	e.h.stats.Errors++
	e.h.mu.Unlock()
	e.failures++
	if e.failures >= maxFailures {
		e.close()
		e.retryAt = time.Now().Add(e.h.opt.OpenRetry)
	}
}

func (e *encoder) setup(w, h int) bool {
	if time.Now().Before(e.retryAt) {
		return false
	}
	e.close()
	e.retryAt = time.Now().Add(e.h.opt.OpenRetry)
	// A size the encoder cannot code fails before the engine is opened, so
	// a capture at such a size does not open the engine at every retry.
	size := h264.Params{Width: w, Height: h, FPS: e.h.opt.FPS, Entropy: h264.CAVLC}
	if err := size.Validate(); err != nil {
		e.h.setErr(err)
		return false
	}
	eng, err := e.h.open()
	if err != nil {
		e.h.setErr(fmt.Errorf("open video engine: %w", err))
		return false
	}
	e.retryAt = time.Time{}
	info := eng.Info()
	entropy := e.h.opt.Entropy
	if entropy == h264.CABAC && !info.CABAC {
		e.h.log.Warn("the video engine has no CABAC; using CAVLC (Constrained Baseline)")
		entropy = h264.CAVLC
	}
	p := h264.Params{Width: w, Height: h, FPS: e.h.opt.FPS, Entropy: entropy, BitRate: e.h.opt.MaxBitrate,
		DisableDeblocking: info.Lossless}
	if err := p.Validate(); err != nil {
		eng.Close()
		e.h.setErr(err)
		e.retryAt = time.Now().Add(e.h.opt.OpenRetry)
		return false
	}
	lay, err := eng.Configure(ve.Config{Width: w, Height: h, CABAC: entropy == h264.CABAC, Surfaces: surfaces})
	if err != nil {
		eng.Close()
		e.h.setErr(fmt.Errorf("configure video engine for %dx%d: %w", w, h, err))
		e.retryAt = time.Now().Add(e.h.opt.OpenRetry)
		return false
	}
	e.eng, e.info, e.params = eng, info, p
	e.w, e.ht = w, h
	e.surface, e.frameNum, e.pending, e.commit, e.failures = -1, 0, 0, 0, 0
	e.buf = make([]byte, lay.StreamBytes)
	e.skipMap = make([]bool, p.MBs())
	retries := 1
	if info.MaxPasses < 2 {
		retries = -1
	}
	e.rc = ratectl.New(ratectl.Config{
		Bitrate: e.h.target(), FPS: float64(e.h.opt.FPS), Pixels: w * h, Buffer: e.h.opt.Buffer,
		QPMin: e.h.opt.QPMin, QPMax: e.h.opt.QPMax, IDRInterval: e.h.opt.IDRInterval, Retries: retries,
	})
	sps, pps := p.SPSNAL(), p.PPSNAL()
	e.h.mu.Lock()
	e.h.cfgID++
	profile := "main"
	if entropy == h264.CAVLC {
		profile = "baseline"
	}
	e.cfg = &StreamConfig{Codec: p.Codec(), Profile: profile, Width: w, Height: h, CodedWidth: p.CodedWidth(),
		CodedHeight: p.CodedHeight(), SPS: sps, PPS: pps, AVCC: h264.AVCC(sps, pps),
		ProfileLevelID: p.ProfileLevelID(), ID: e.h.cfgID}
	e.h.stats.Engine, e.h.stats.Codec, e.h.stats.Width, e.h.stats.Height = info.Name, e.cfg.Codec, w, h
	e.h.stats.Error = ""
	e.h.profile = profile
	e.h.mu.Unlock()
	e.h.log.Info("h264 encoder configured", "engine", info.Name, "width", w, "height", h, "codec", e.cfg.Codec)
	return true
}

// avg moves a moving average a tenth of the way to v.
func avg(a *float64, v time.Duration) {
	ms := float64(v.Microseconds()) / 1000
	if *a == 0 {
		*a = ms
	} else {
		*a += 0.1 * (ms - *a)
	}
}

func (e *encoder) frame(f *stream.Frame) {
	e.lastFrame = time.Now()
	if !f.Dequeued.IsZero() {
		e.h.mu.Lock()
		avg(&e.h.stats.WaitMs, time.Since(f.Dequeued))
		e.h.mu.Unlock()
	}
	w, h, ok := JPEGSize(f.Data)
	if !ok {
		return
	}
	if e.eng == nil || w != e.w || h != e.ht {
		if !e.setup(w, h) {
			return
		}
	}
	e.rc.SetBitrate(e.h.target())
	if e.h.takeIDRRequest(time.Now()) {
		e.rc.RequestIDR()
	}
	if !f.Dup {
		e.stale = true
	}
	changed := e.stale || e.surface < 0
	d := e.rc.Plan(f.Time, changed)
	var au *AccessUnit
	if d.Type == ratectl.Skip {
		au = e.skip(d)
	} else {
		if l := e.h.opt.EngineLock; l != nil {
			l.Lock()
			defer l.Unlock()
		}
		if changed && !e.decode(f) {
			return
		}
		au = e.encode(d)
	}
	if au == nil {
		return
	}
	e.seq++
	au.Seq, au.Capture, au.Dequeued, au.Encoded, au.Config = e.seq, f.Time, f.Dequeued, time.Now(), e.cfg
	if !f.Dequeued.IsZero() && !au.Skip {
		e.h.mu.Lock()
		avg(&e.h.stats.FrameMs, au.Encoded.Sub(f.Dequeued))
		e.h.mu.Unlock()
	}
	e.h.publish(au, e.rc.Stats())
}

// quietAfter is how long the capture must be silent before refresh
// encodes a requested IDR frame from the current picture; while frames
// come in, the next one carries it.
const quietAfter = 100 * time.Millisecond

// refresh sends an IDR frame that a viewer asked for (a join, a loss) from
// the picture in the current surface when no new capture frame comes to
// carry it, for example when the request had to wait for MinIDRGap and
// the capture then went quiet. The access unit gets the picture's capture
// time plus 1 ms, so that each access unit has its own timestamp (decoders
// and RTP use it to tell frames apart).
func (e *encoder) refresh() {
	if e.eng == nil || e.surface < 0 || e.rc == nil {
		return
	}
	now := time.Now()
	if now.Sub(e.lastFrame) < quietAfter {
		return
	}
	if !e.h.takeIDRRequest(now) {
		return
	}
	e.rc.SetBitrate(e.h.target())
	e.rc.RequestIDR()
	d := e.rc.Plan(now, false)
	if l := e.h.opt.EngineLock; l != nil {
		l.Lock()
		defer l.Unlock()
	}
	au := e.encode(d)
	if au == nil {
		return
	}
	e.lastCapture = e.lastCapture.Add(time.Millisecond)
	e.seq++
	au.Seq, au.Capture, au.Dequeued, au.Encoded, au.Config = e.seq, e.lastCapture, e.lastRead, time.Now(), e.cfg
	e.h.publish(au, e.rc.Stats())
}

func (e *encoder) decode(f *stream.Frame) bool {
	s := 0
	if e.surface == 0 {
		s = 1
	}
	start := time.Now()
	res, err := e.eng.Decode(f.Data, s)
	if err == nil {
		e.h.mu.Lock()
		avg(&e.h.stats.DecodeMs, time.Since(start))
		e.h.mu.Unlock()
	}
	switch {
	case errors.Is(err, ve.StatusJPEGSize):
		e.h.log.Info("capture size changed", "width", res.Width, "height", res.Height)
		e.close()
		e.retryAt = time.Time{}
		return false
	case errors.Is(err, ve.StatusJPEGBad), errors.Is(err, ve.StatusJPEGUnsupported):
		e.h.log.Debug("jpeg not decoded", "err", err)
		return false
	case err != nil:
		e.fail(err)
		return false
	}
	e.surface = s
	e.stale = false
	e.lastCapture, e.lastRead = f.Time, f.Dequeued
	return true
}

func unit(typ int, refIdc int, rbsp []byte, bits int) ve.Unit {
	return ve.Unit{Data: append([]byte{h264.NALHeader(refIdc, typ)}, rbsp...), Bits: 8 + bits}
}

func (e *encoder) deblock() (int, int, int) {
	if e.params.DisableDeblocking {
		return 1, 0, 0
	}
	return 0, e.params.DeblockAlpha, e.params.DeblockBeta
}

func (e *encoder) encode(d ratectl.Decision) *AccessUnit {
	idc, alpha, beta := e.deblock()
	for {
		idr := d.Type == ratectl.IDR
		hdr := h264.SliceHeader{IDR: idr, IDRPicID: e.idrID, QP: d.QP}
		if !idr {
			hdr.FrameNum = (e.frameNum + 1) % h264.MaxFrameNum
		}
		var units []ve.Unit
		if idr {
			sps, pps := e.params.SPS(), e.params.PPS()
			units = append(units, unit(h264.NALSPS, 3, sps, 8*len(sps)), unit(h264.NALPPS, 3, pps, 8*len(pps)))
		}
		sh, bits := e.params.SliceHeaderBits(hdr)
		units = append(units, unit(hdr.NALType(), h264.NALRefIdc, sh, bits))
		ref := uint32(0)
		if e.pending != e.commit {
			ref = e.pending
		}
		start := time.Now()
		res, err := e.eng.Encode(&ve.EncodeRequest{
			Surface: e.surface, Key: idr, Wide: d.Wide, ReferencePass: ref, QP: d.QP,
			CABACInitIDC: e.params.CABACInitIDC, DeblockIDC: idc, Alpha: alpha, Beta: beta,
			Units: units, Stream: e.buf,
		})
		e.encTime += time.Since(start)
		e.encCount++
		if err != nil {
			switch {
			case errors.Is(err, ve.StatusStreamFull):
				if n, again := e.rc.Overflow(d); again {
					d = n
					continue
				}
				if !idr {
					return e.skip(ratectl.Decision{Type: ratectl.Skip, QP: d.QP})
				}
				return nil
			case errors.Is(err, ve.StatusNoReference), errors.Is(err, ve.StatusNoPass):
				e.h.log.Warn("h264 reference lost; sending an IDR frame", "err", err)
				e.rc.Reset()
				e.pending, e.commit = 0, 0
				return nil
			}
			e.fail(err)
			return nil
		}
		e.failures = 0
		if ref != 0 {
			e.commit = ref
		}
		size := 8 * len(res.Stream)
		if n, again := e.rc.Check(d, size); again {
			d = n
			continue
		}
		e.pending = res.PassID
		e.rc.Commit(d, size)
		if idr {
			e.frameNum = 0
			e.idrID ^= 1
		} else {
			e.frameNum = hdr.FrameNum
		}
		e.h.mu.Lock()
		e.h.stats.EncodeMs = float64(e.encTime.Microseconds()) / 1000 / float64(e.encCount)
		e.h.mu.Unlock()
		if e.encCount >= 300 {
			e.encTime, e.encCount = e.encTime/2, e.encCount/2
		}
		return &AccessUnit{Data: bytes.Clone(res.Stream), Key: idr, QP: d.QP}
	}
}

// skip writes a P frame in which every macroblock is P_Skip. It repeats
// the reference exactly (zero motion, no residual, no edge filtering), so
// the engine's reference stays equal to the decoder's without an engine
// call.
func (e *encoder) skip(d ratectl.Decision) *AccessUnit {
	hdr := h264.SliceHeader{FrameNum: (e.frameNum + 1) % h264.MaxFrameNum, QP: d.QP}
	var w h264.BitWriter
	e.params.WriteSliceHeader(&w, hdr)
	if err := e.params.WriteSliceData(&w, false, d.QP, nil, e.skipMap); err != nil {
		e.fail(err)
		return nil
	}
	data := h264.AppendAnnexB(nil, h264.NAL(h264.NALRefIdc, h264.NALSlice, w.Bytes()))
	e.rc.Commit(d, 8*len(data))
	e.frameNum = hdr.FrameNum
	return &AccessUnit{Data: data, Skip: true, QP: d.QP}
}
