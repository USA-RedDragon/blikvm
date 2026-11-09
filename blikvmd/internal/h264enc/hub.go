// Package h264enc encodes the captured MJPEG frames to H.264 for the
// viewers that ask for it. The hub subscribes to the capture only while at
// least one H.264 viewer exists, runs the rate control, hands frames to a
// video engine, and fans the access units out. A viewer that cannot keep
// up loses frames up to the next IDR frame; the capture never waits.
package h264enc

import (
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/USA-RedDragon/blikvm/blikvmd/internal/h264"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/ratectl"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/stream"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/ve"
)

// FrameSub is a capture subscription that also delivers duplicate frames.
type FrameSub interface {
	C() <-chan *stream.Frame
	Close()
}

// Source subscribes to the capture.
type Source func() FrameSub

// BrokerSource adapts a capture broker.
func BrokerSource(b *stream.Broker) Source {
	return func() FrameSub { return b.SubscribeAll() }
}

// Opener opens a video engine session.
type Opener func() (ve.Engine, error)

// Options configures the hub. Zero values get defaults.
type Options struct {
	Entropy        h264.Entropy
	FPS            int
	DefaultBitrate int
	MinBitrate     int
	MaxBitrate     int
	QPMin, QPMax   int
	Buffer         time.Duration
	IDRInterval    time.Duration
	// MinIDRGap limits IDR frames that viewers ask for (join, loss).
	MinIDRGap time.Duration
	// IdleStop is how long the encoder keeps running without viewers.
	IdleStop time.Duration
	// Queue is the number of access units buffered per viewer.
	Queue int
	// MaxViewers limits concurrent viewers; 0 means no limit.
	MaxViewers int
	// OpenRetry is the wait before opening the engine again after a failure.
	OpenRetry time.Duration
	// EngineLock, if set, is held while a frame is decoded and encoded.
	// Hubs whose sessions share one video engine share it, so that the
	// engine works through one frame at a time instead of interleaving the
	// jobs of two frames, which would make both late.
	EngineLock *sync.Mutex
}

func (o *Options) defaults() {
	if o.FPS <= 0 {
		o.FPS = 30
	}
	if o.DefaultBitrate <= 0 {
		o.DefaultBitrate = 8_000_000
	}
	if o.MaxBitrate <= 0 {
		o.MaxBitrate = max(o.DefaultBitrate, 50_000_000)
	}
	if o.MinBitrate <= 0 {
		o.MinBitrate = 500_000
	}
	if o.QPMax <= 0 {
		o.QPMax = 51
	}
	if o.MinIDRGap <= 0 {
		o.MinIDRGap = 500 * time.Millisecond
	}
	if o.IdleStop <= 0 {
		o.IdleStop = 3 * time.Second
	}
	if o.Queue <= 0 {
		o.Queue = 16
	}
	if o.OpenRetry <= 0 {
		o.OpenRetry = 2 * time.Second
	}
}

// StreamConfig describes the stream. It changes only with an IDR frame.
type StreamConfig struct {
	// Codec is the RFC 6381 codec string, for example "avc1.4D0028".
	Codec       string `json:"codec"`
	Profile     string `json:"profile"`
	Width       int    `json:"width"`
	Height      int    `json:"height"`
	CodedWidth  int    `json:"coded_width"`
	CodedHeight int    `json:"coded_height"`
	// SPS and PPS are NAL units without start codes.
	SPS []byte `json:"-"`
	PPS []byte `json:"-"`
	// AVCC is the AVCDecoderConfigurationRecord.
	AVCC []byte `json:"avcc"`
	// ProfileLevelID is the SDP profile-level-id of the profile.
	ProfileLevelID string `json:"-"`
	// ID increases with every new configuration.
	ID uint32 `json:"id"`
}

// AccessUnit is one coded picture. Data must not be modified.
type AccessUnit struct {
	// Data is an Annex B byte stream; IDR frames start with SPS and PPS.
	Data []byte
	Key  bool
	Skip bool
	// Seq counts access units from 1 per encoder run.
	Seq uint64
	// Capture is when the device captured the frame.
	Capture time.Time
	// Dequeued is when the capture broker read the frame from the device.
	Dequeued time.Time
	// Encoded is when the access unit was ready.
	Encoded time.Time
	QP      int
	Config  *StreamConfig
}

// Stats describes the encoder.
type Stats struct {
	Running    bool    `json:"running"`
	Viewers    int     `json:"viewers"`
	Engine     string  `json:"engine,omitempty"`
	Codec      string  `json:"codec,omitempty"`
	Width      int     `json:"width,omitempty"`
	Height     int     `json:"height,omitempty"`
	FPS        float64 `json:"fps"`
	Bitrate    float64 `json:"bitrate"`
	Target     int     `json:"target"`
	QP         int     `json:"qp"`
	BufferFill float64 `json:"buffer_fill"`
	EncodeMs   float64 `json:"encode_ms"`
	// DecodeMs is the JPEG decode time per changed frame, WaitMs the time
	// from the capture read until the encoder takes the frame, and
	// FrameMs the time from the capture read to a finished access unit;
	// all are moving averages.
	DecodeMs float64 `json:"decode_ms"`
	WaitMs   float64 `json:"wait_ms"`
	FrameMs  float64 `json:"frame_ms"`
	Frames   uint64  `json:"frames"`
	IDRs     uint64  `json:"idrs"`
	Skips    uint64  `json:"skips"`
	Retries  uint64  `json:"retries"`
	Errors   uint64  `json:"errors"`
	Drops    uint64  `json:"viewer_drops"`
	Error    string  `json:"error,omitempty"`
	// Limit says what sets Target: "preset", "minimum", or the link
	// estimate reason of the viewer with the lowest rate.
	Limit string `json:"limit,omitempty"`
	// Links describes each viewer's link.
	Links []LinkStats `json:"links,omitempty"`
}

// LinkStats is a transport's view of one viewer's link.
type LinkStats struct {
	Transport string `json:"transport"`
	Preset    string `json:"preset,omitempty"`
	// Ceiling is the preset's rate, Estimate the link estimate, both in
	// bit/s. Reason says why the estimate last changed or holds.
	Ceiling  int     `json:"ceiling"`
	Estimate int     `json:"estimate"`
	Reason   string  `json:"reason"`
	QueueMs  float64 `json:"queue_ms"`
	LinkRate int     `json:"link_rate,omitempty"`
	SentRate int     `json:"sent_rate"`
	Feedback bool    `json:"feedback"`
	Drops    uint64  `json:"drops"`
	// SendMs is the time to hand one frame to the network (WebRTC:
	// packetize, encrypt and send; WebSocket: write both messages).
	SendMs float64 `json:"send_ms"`
	// DriftPPM is how fast the one-way delay drifts with no queue (the
	// receiver's clock against the board's), as the queue estimate removes
	// it.
	DriftPPM float64 `json:"drift_ppm"`
}

// ErrTooManyViewers is returned by Join when MaxViewers are connected.
var ErrTooManyViewers = errors.New("too many H.264 viewers")

// Hub runs the encoder while viewers exist.
type Hub struct {
	src  Source
	open Opener
	opt  Options
	log  *slog.Logger

	mu         sync.Mutex
	viewers    map[*Viewer]struct{}
	running    bool
	idleSince  time.Time
	wantIDR    bool
	lastForced time.Time
	stats      Stats
	window     []sample
	cfgID      uint32
	profile    string
}

type sample struct {
	t    time.Time
	bits int
}

// NewHub returns a hub.
func NewHub(src Source, open Opener, opt Options, log *slog.Logger) *Hub {
	opt.defaults()
	return &Hub{src: src, open: open, opt: opt, log: log, viewers: map[*Viewer]struct{}{}}
}

// Options returns the effective options.
func (h *Hub) Options() Options { return h.opt }

// Viewer receives access units.
type Viewer struct {
	h       *Hub
	ch      chan *AccessUnit
	waitKey bool
	bitrate int
	limit   int
	drops   uint64
	link    *LinkStats
}

// Report publishes the transport's view of the link for Stats.
func (v *Viewer) Report(l LinkStats) {
	v.h.mu.Lock()
	l.Drops = v.drops
	v.link = &l
	v.h.mu.Unlock()
}

// Join adds a viewer that asks for bitrate bits per second (0 for the
// default) and starts the encoder if needed. The first access unit the
// viewer gets is an IDR frame.
func (h *Hub) Join(bitrate int) (*Viewer, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.opt.MaxViewers > 0 && len(h.viewers) >= h.opt.MaxViewers {
		return nil, ErrTooManyViewers
	}
	v := &Viewer{h: h, ch: make(chan *AccessUnit, h.opt.Queue), waitKey: true, bitrate: bitrate}
	h.viewers[v] = struct{}{}
	h.wantIDR = true
	if !h.running {
		h.running = true
		h.idleSince = time.Time{}
		go h.run()
	}
	return v, nil
}

// C returns the access unit channel.
func (v *Viewer) C() <-chan *AccessUnit { return v.ch }

// Close removes the viewer.
func (v *Viewer) Close() {
	v.h.mu.Lock()
	delete(v.h.viewers, v)
	v.h.mu.Unlock()
}

// RequestKeyframe asks for an IDR frame, for example after a decoder
// error or a picture loss report. The viewer keeps getting the frames
// before it; a decoder skips them until the IDR frame.
func (v *Viewer) RequestKeyframe() {
	v.h.mu.Lock()
	v.h.wantIDR = true
	v.h.mu.Unlock()
}

// SetBitrate sets the requested rate (0 for the default).
func (v *Viewer) SetBitrate(bps int) {
	v.h.mu.Lock()
	v.bitrate = bps
	v.h.mu.Unlock()
}

// SetLimit caps the rate for this viewer, for example from a bandwidth
// estimate. 0 removes the cap.
func (v *Viewer) SetLimit(bps int) {
	v.h.mu.Lock()
	v.limit = bps
	v.h.mu.Unlock()
}

// Link returns the last link report of this viewer.
func (v *Viewer) Link() (LinkStats, bool) {
	v.h.mu.Lock()
	defer v.h.mu.Unlock()
	if v.link == nil {
		return LinkStats{}, false
	}
	return *v.link, true
}

// Drops returns how often the viewer's queue overflowed.
func (v *Viewer) Drops() uint64 {
	v.h.mu.Lock()
	defer v.h.mu.Unlock()
	return v.drops
}

// offer queues au for the viewer. It is called with the hub lock held.
func (v *Viewer) offer(au *AccessUnit) {
	if v.waitKey {
		if !au.Key {
			return
		}
		v.waitKey = false
	}
	select {
	case v.ch <- au:
		return
	default:
	}
	for len(v.ch) > 0 {
		select {
		case <-v.ch:
		default:
		}
	}
	v.drops++
	v.h.stats.Drops++
	if au.Key {
		v.ch <- au
		return
	}
	v.waitKey = true
	v.h.wantIDR = true
}

// Profile returns the profile of the running stream ("main" or
// "baseline"), or "" before the engine is set up.
func (h *Hub) Profile() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.profile
}

// Viewers returns the number of viewers.
func (h *Hub) Viewers() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.viewers)
}

// target returns the rate for the encoder: the smallest requested or
// limited rate of all viewers, within the configured bounds.
func (h *Hub) target() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	t := h.opt.MaxBitrate
	if len(h.viewers) == 0 {
		t = h.opt.DefaultBitrate
	}
	for v := range h.viewers {
		b := v.bitrate
		if b <= 0 {
			b = h.opt.DefaultBitrate
		}
		if v.limit > 0 && v.limit < b {
			b = v.limit
		}
		t = min(t, b)
	}
	return max(h.opt.MinBitrate, min(h.opt.MaxBitrate, t))
}

func (h *Hub) takeIDRRequest(now time.Time) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.wantIDR || now.Sub(h.lastForced) < h.opt.MinIDRGap {
		return false
	}
	h.wantIDR = false
	h.lastForced = now
	return true
}

// stopIfIdle ends the run after IdleStop without viewers. It calls stop
// (which closes the engine) before it marks the hub stopped, so a viewer
// that joins at that moment starts a run that can open the engine.
func (h *Hub) stopIfIdle(stop func()) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.viewers) > 0 {
		h.idleSince = time.Time{}
		return false
	}
	if h.idleSince.IsZero() {
		h.idleSince = time.Now()
	}
	if time.Since(h.idleSince) < h.opt.IdleStop {
		return false
	}
	stop()
	h.running = false
	return true
}

func (h *Hub) setErr(err error) {
	h.mu.Lock()
	if err == nil {
		h.stats.Error = ""
	} else {
		h.stats.Error = err.Error()
	}
	h.mu.Unlock()
}

func (h *Hub) publish(au *AccessUnit, rc ratectl.Stats) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.window = append(h.window, sample{t: au.Encoded, bits: 8 * len(au.Data)})
	cut := 0
	for cut < len(h.window) && au.Encoded.Sub(h.window[cut].t) > 2*time.Second {
		cut++
	}
	h.window = h.window[cut:]
	h.stats.QP, h.stats.Target, h.stats.BufferFill = rc.QP, rc.Bitrate, rc.BufferFill
	h.stats.Frames, h.stats.IDRs, h.stats.Skips, h.stats.Retries = rc.Frames, rc.IDRs, rc.Skips, rc.Retries
	for v := range h.viewers {
		v.offer(au)
	}
}

// Stats returns the encoder statistics.
func (h *Hub) Stats() Stats {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.stats
	s.Running = h.running
	s.Viewers = len(h.viewers)
	s.Limit = "preset"
	best := -1
	for v := range h.viewers {
		b := v.bitrate
		if b <= 0 {
			b = h.opt.DefaultBitrate
		}
		limited := v.limit > 0 && v.limit < b
		if limited {
			b = v.limit
		}
		if v.link != nil {
			s.Links = append(s.Links, *v.link)
		}
		if best < 0 || b < best {
			best = b
			s.Limit = "preset"
			if limited && v.link != nil {
				s.Limit = v.link.Reason
			} else if limited {
				s.Limit = "link estimate"
			}
		}
	}
	if best >= 0 && best < h.opt.MinBitrate {
		s.Limit = "minimum"
	}
	if n := len(h.window); n > 1 && s.Running {
		span := h.window[n-1].t.Sub(h.window[0].t).Seconds()
		if span > 0 {
			bits := 0
			for _, w := range h.window[1:] {
				bits += w.bits
			}
			s.FPS = float64(n-1) / span
			s.Bitrate = float64(bits) / span
		}
	}
	return s
}

func (h *Hub) run() {
	sub := h.src()
	defer sub.Close()
	e := &encoder{h: h, surface: -1}
	defer e.close()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case f := <-sub.C():
			e.frame(f)
		case <-tick.C:
			e.refresh()
		}
		if h.stopIfIdle(e.close) {
			return
		}
	}
}

// JPEGSize returns the frame size from the SOF marker of a JPEG.
func JPEGSize(b []byte) (int, int, bool) {
	if len(b) < 4 || b[0] != 0xff || b[1] != 0xd8 {
		return 0, 0, false
	}
	i := 2
	for i+4 <= len(b) {
		if b[i] != 0xff {
			return 0, 0, false
		}
		m := b[i+1]
		if m == 0xff {
			i++
			continue
		}
		if m == 0xd8 || m == 0x01 || (m >= 0xd0 && m <= 0xd7) {
			i += 2
			continue
		}
		n := int(b[i+2])<<8 | int(b[i+3])
		if n < 2 || i+2+n > len(b) {
			return 0, 0, false
		}
		if m >= 0xc0 && m <= 0xcf && m != 0xc4 && m != 0xc8 && m != 0xcc {
			if n < 7 {
				return 0, 0, false
			}
			hgt := int(b[i+5])<<8 | int(b[i+6])
			wid := int(b[i+7])<<8 | int(b[i+8])
			return wid, hgt, wid > 0 && hgt > 0
		}
		if m == 0xda {
			return 0, 0, false
		}
		i += 2 + n
	}
	return 0, 0, false
}
