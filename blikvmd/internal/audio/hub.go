// Package audio captures the HDMI audio of the capture chip while at least
// one listener exists, cuts it into fixed frames, encodes them to Opus (or
// passes raw PCM), and fans the packets out. A listener that cannot keep up
// loses packets and sees a gap; the capture never waits.
package audio

import (
	"encoding/binary"
	"errors"
	"log/slog"
	"sync"
	"time"
)

// Source is an open capture stream of interleaved signed 16-bit frames.
type Source interface {
	// Read fills buf and returns the frames read and the capture time of
	// the first one. ErrGap means frames were lost before the next Read.
	Read(buf []int16) (int, time.Time, error)
	// Stop makes a blocked Read return.
	Stop()
	Close() error
}

// ErrGap is returned by a Source when frames were lost.
var ErrGap = errors.New("audio: frames lost")

// Opener opens the capture.
type Opener func() (Source, error)

// Encoder codes one frame of PCM.
type Encoder interface {
	Encode(pcm []int16, out []byte) (int, error)
	SetBitrate(bps int) error
}

// NewEncoder creates an encoder for the options.
type NewEncoder func(o Options) (Encoder, error)

// Format is what a listener receives.
type Format int

const (
	// Opus packets, one per frame.
	Opus Format = iota
	// PCM is the raw frames, interleaved signed 16-bit little endian.
	PCM
)

// Options configures the hub. Zero values get defaults.
type Options struct {
	Rate     int
	Channels int
	// Frame is the duration of one packet.
	Frame time.Duration
	// Bitrate is the Opus rate in bit/s when no listener asks for less.
	Bitrate int
	// MinBitrate is the lowest rate a listener can ask for.
	MinBitrate int
	// LowBitrate is the rate of the "low" preset.
	LowBitrate int
	// Complexity is the Opus encoder complexity, 0 to 10.
	Complexity int
	// IdleStop is how long the capture runs without listeners.
	IdleStop time.Duration
	// OpenRetry is the wait before opening the capture again.
	OpenRetry time.Duration
	// Queue is the number of packets buffered per listener.
	Queue int
}

func (o *Options) defaults() {
	if o.Rate <= 0 {
		o.Rate = 48000
	}
	if o.Channels <= 0 {
		o.Channels = 2
	}
	if o.Frame <= 0 {
		o.Frame = 10 * time.Millisecond
	}
	if o.Bitrate <= 0 {
		o.Bitrate = 128_000
	}
	if o.MinBitrate <= 0 {
		o.MinBitrate = 24_000
	}
	if o.LowBitrate <= 0 {
		o.LowBitrate = 48_000
	}
	if o.Complexity < 0 || o.Complexity > 10 {
		o.Complexity = 10
	}
	if o.IdleStop <= 0 {
		o.IdleStop = 2 * time.Second
	}
	if o.OpenRetry <= 0 {
		o.OpenRetry = 2 * time.Second
	}
	if o.Queue <= 0 {
		o.Queue = 50
	}
}

// FrameSamples is the number of frames (samples per channel) in a packet.
func (o Options) FrameSamples() int { return int(int64(o.Rate) * int64(o.Frame) / int64(time.Second)) }

// Packet is one frame of audio. Data must not be modified.
type Packet struct {
	Data []byte
	// Seq counts frames from 1 per capture run, including lost ones.
	Seq uint64
	// Capture is the capture time of the first sample.
	Capture time.Time
	// Samples is the number of samples per channel.
	Samples int
	// Gap is set on the first packet after lost frames, for this listener.
	Gap bool
	// Encoded is when the packet was ready.
	Encoded time.Time
}

// Stats describes the capture and the encoder.
type Stats struct {
	Running   bool    `json:"running"`
	Listeners int     `json:"listeners"`
	Rate      int     `json:"rate"`
	Channels  int     `json:"channels"`
	FrameMs   float64 `json:"frame_ms"`
	Bitrate   int     `json:"bitrate"`
	SentRate  float64 `json:"sent_rate"`
	EncodeMs  float64 `json:"encode_ms"`
	// ReadMs is the time from the capture of a frame's first sample to
	// the end of its encode, a moving average.
	ReadMs   float64 `json:"read_ms"`
	Packets  uint64  `json:"packets"`
	Gaps     uint64  `json:"gaps"`
	Drops    uint64  `json:"listener_drops"`
	Errors   uint64  `json:"errors"`
	Error    string  `json:"error,omitempty"`
	Period   int     `json:"period,omitempty"`
	Buffered int     `json:"buffer,omitempty"`
}

// Hub runs the capture while listeners exist.
type Hub struct {
	open   Opener
	newEnc NewEncoder
	opt    Options
	log    *slog.Logger

	mu        sync.Mutex
	listeners map[*Listener]struct{}
	running   bool
	stats     Stats
	window    []sample
	now       func() time.Time
}

type sample struct {
	t    time.Time
	bits int
}

// NewHub returns a hub. newEnc may be nil if only PCM is offered.
func NewHub(open Opener, newEnc NewEncoder, opt Options, log *slog.Logger) *Hub {
	opt.defaults()
	if log == nil {
		log = slog.Default()
	}
	return &Hub{open: open, newEnc: newEnc, opt: opt, log: log, listeners: map[*Listener]struct{}{}, now: time.Now}
}

// Options returns the effective options.
func (h *Hub) Options() Options { return h.opt }

// HasOpus reports whether the hub can encode Opus.
func (h *Hub) HasOpus() bool { return h.newEnc != nil }

// Listener receives packets.
type Listener struct {
	h       *Hub
	ch      chan *Packet
	format  Format
	bitrate int
	gap     bool
	drops   uint64
}

// ErrNoOpus is returned by Join for Opus when the hub has no encoder.
var ErrNoOpus = errors.New("audio: no Opus encoder")

// Join adds a listener for format at bitrate bit/s (0 for the default;
// ignored for PCM) and starts the capture if needed.
func (h *Hub) Join(f Format, bitrate int) (*Listener, error) {
	if f == Opus && h.newEnc == nil {
		return nil, ErrNoOpus
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	l := &Listener{h: h, ch: make(chan *Packet, h.opt.Queue), format: f, bitrate: bitrate}
	h.listeners[l] = struct{}{}
	if !h.running {
		h.running = true
		go h.run()
	}
	return l, nil
}

// C returns the packet channel.
func (l *Listener) C() <-chan *Packet { return l.ch }

// Format returns the listener's format.
func (l *Listener) Format() Format { return l.format }

// Close removes the listener.
func (l *Listener) Close() {
	l.h.mu.Lock()
	delete(l.h.listeners, l)
	l.h.mu.Unlock()
}

// SetBitrate changes the requested Opus rate (0 for the default).
func (l *Listener) SetBitrate(bps int) {
	l.h.mu.Lock()
	l.bitrate = bps
	l.h.mu.Unlock()
}

// Drops returns how many packets the listener lost to a full queue.
func (l *Listener) Drops() uint64 {
	l.h.mu.Lock()
	defer l.h.mu.Unlock()
	return l.drops
}

// offer queues p. It is called with the hub lock held.
func (l *Listener) offer(p Packet) {
	if l.gap {
		p.Gap = true
	}
	select {
	case l.ch <- &p:
		l.gap = false
	default:
		l.drops++
		l.h.stats.Drops++
		l.gap = true
	}
}

// Stats returns the current statistics.
func (h *Hub) Stats() Stats {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.stats
	s.Running = h.running
	s.Listeners = len(h.listeners)
	s.Rate, s.Channels = h.opt.Rate, h.opt.Channels
	s.FrameMs = float64(h.opt.Frame.Microseconds()) / 1000
	s.SentRate = h.rateLocked()
	return s
}

func (h *Hub) rateLocked() float64 {
	if len(h.window) < 2 {
		return 0
	}
	bits := 0
	for _, s := range h.window[1:] {
		bits += s.bits
	}
	d := h.window[len(h.window)-1].t.Sub(h.window[0].t).Seconds()
	if d <= 0 {
		return 0
	}
	return float64(bits) / d
}

// bitrateLocked is the lowest rate an Opus listener asks for.
func (h *Hub) bitrateLocked() int {
	b := h.opt.Bitrate
	for l := range h.listeners {
		if l.format == Opus && l.bitrate > 0 && l.bitrate < b {
			b = l.bitrate
		}
	}
	return max(b, h.opt.MinBitrate)
}

func (h *Hub) wants() (opus, pcm bool) {
	for l := range h.listeners {
		if l.format == Opus {
			opus = true
		} else {
			pcm = true
		}
	}
	return
}

func avgMs(a *float64, d time.Duration) {
	ms := float64(d.Microseconds()) / 1000
	if *a == 0 {
		*a = ms
	} else {
		*a += 0.05 * (ms - *a)
	}
}

// run opens the capture and reads until no listener is left for
// IdleStop.
func (h *Hub) run() {
	var idle time.Time
	for {
		h.mu.Lock()
		if len(h.listeners) == 0 {
			if idle.IsZero() {
				idle = h.now()
			}
			if h.now().Sub(idle) >= h.opt.IdleStop {
				h.running = false
				h.stats.Error = ""
				h.window = nil
				h.mu.Unlock()
				return
			}
		} else {
			idle = time.Time{}
		}
		h.mu.Unlock()
		src, err := h.open()
		if err != nil {
			h.mu.Lock()
			h.stats.Errors++
			h.stats.Error = err.Error()
			h.mu.Unlock()
			h.log.Warn("audio capture open failed", "err", err)
			time.Sleep(h.opt.OpenRetry)
			continue
		}
		if p, ok := src.(interface{ Params() (int, int) }); ok {
			per, buf := p.Params()
			h.mu.Lock()
			h.stats.Period, h.stats.Buffered = per, buf
			h.mu.Unlock()
		}
		h.log.Info("audio capture started")
		err = h.capture(src)
		_ = src.Close()
		if err == nil {
			h.log.Info("audio capture stopped")
			return
		}
		h.mu.Lock()
		h.stats.Errors++
		h.stats.Error = err.Error()
		h.mu.Unlock()
		h.log.Warn("audio capture failed", "err", err)
		time.Sleep(h.opt.OpenRetry)
	}
}

// capture reads frames until the hub is idle or the source fails. When
// it returns nil, it has already marked the hub as stopped.
func (h *Hub) capture(src Source) error {
	n := h.opt.FrameSamples()
	ch := h.opt.Channels
	rate := h.opt.Rate
	frame := make([]int16, n*ch)
	chunk := make([]int16, n*ch)
	fill := 0
	var start time.Time
	var seq uint64
	var clock sampleClock
	var enc Encoder
	encRate := 0
	out := make([]byte, 1500)
	gap := false
	var idle time.Time
	for {
		k, at, err := src.Read(chunk)
		if errors.Is(err, ErrGap) {
			gap = true
			fill = 0
			clock.reset()
			h.mu.Lock()
			h.stats.Gaps++
			h.mu.Unlock()
			continue
		}
		if err != nil {
			return err
		}
		at = clock.update(at, k, rate)
		off := 0
		for off < k {
			if fill == 0 {
				start = at.Add(time.Duration(off) * time.Second / time.Duration(rate))
			}
			m := min(k-off, n-fill)
			copy(frame[fill*ch:], chunk[off*ch:(off+m)*ch])
			fill += m
			off += m
			if fill < n {
				continue
			}
			fill = 0
			seq++
			h.mu.Lock()
			wantOpus, wantPCM := h.wants()
			bitrate := h.bitrateLocked()
			if len(h.listeners) == 0 {
				if idle.IsZero() {
					idle = h.now()
				}
				if h.now().Sub(idle) >= h.opt.IdleStop {
					h.running = false
					h.window = nil
					h.mu.Unlock()
					return nil
				}
			} else {
				idle = time.Time{}
			}
			h.mu.Unlock()
			var opusPkt []byte
			var encTime time.Duration
			if wantOpus {
				if enc == nil {
					e, err := h.newEnc(h.opt)
					if err != nil {
						return err
					}
					enc, encRate = e, 0
				}
				if bitrate != encRate {
					if err := enc.SetBitrate(bitrate); err != nil {
						return err
					}
					encRate = bitrate
				}
				t0 := time.Now()
				m, err := enc.Encode(frame, out)
				encTime = time.Since(t0)
				if err != nil {
					h.mu.Lock()
					h.stats.Errors++
					h.stats.Error = err.Error()
					h.mu.Unlock()
					continue
				}
				opusPkt = append([]byte(nil), out[:m]...)
			}
			var pcmPkt []byte
			if wantPCM {
				pcmPkt = make([]byte, len(frame)*2)
				for i, s := range frame {
					binary.LittleEndian.PutUint16(pcmPkt[2*i:], uint16(s)) //nolint:gosec // S16_LE bytes are the two's complement bits of the sample
				}
			}
			now := h.now()
			h.mu.Lock()
			h.stats.Packets++
			h.stats.Bitrate = bitrate
			if wantOpus {
				avgMs(&h.stats.EncodeMs, encTime)
				h.window = append(h.window, sample{now, len(opusPkt) * 8})
				for len(h.window) > 2 && now.Sub(h.window[0].t) > 2*time.Second {
					h.window = h.window[1:]
				}
			}
			avgMs(&h.stats.ReadMs, now.Sub(start))
			for l := range h.listeners {
				p := Packet{Seq: seq, Capture: start, Samples: n, Gap: gap, Encoded: now}
				if l.format == Opus {
					p.Data = opusPkt
				} else {
					p.Data = pcmPkt
				}
				if p.Data != nil {
					l.offer(p)
				}
			}
			h.mu.Unlock()
			gap = false
		}
	}
}

// sampleClock smooths the capture times of the chunks: the time of a
// sample follows the sample count, pulled slowly towards the device's
// timestamps, so jitter in when the driver reports a chunk does not show
// as jitter in the packet times. A jump of more than 20 ms restarts it.
type sampleClock struct {
	base    time.Time
	samples int64
}

func (c *sampleClock) reset() { c.base = time.Time{} }

func (c *sampleClock) update(at time.Time, k, rate int) time.Time {
	if c.base.IsZero() {
		c.base, c.samples = at, 0
	}
	est := c.base.Add(time.Duration(c.samples) * time.Second / time.Duration(rate))
	d := at.Sub(est)
	if d > 20*time.Millisecond || d < -20*time.Millisecond {
		c.base, c.samples = at, 0
		est = at
	} else {
		c.base = c.base.Add(d / 32)
		est = est.Add(d / 32)
	}
	c.samples += int64(k)
	return est
}
