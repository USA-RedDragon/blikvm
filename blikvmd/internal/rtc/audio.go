package rtc

import (
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/USA-RedDragon/blikvm/blikvmd/internal/audio"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/clock"
	"github.com/pion/randutil"
	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
)

// opusFmtp says the stream is stereo (RFC 7587). pion answers with the
// browser's own fmtp line, so the page also adds stereo=1 to its offer and
// to the answer; without it browsers decode the stream as mono.
const opusFmtp = "minptime=10;useinbandfec=0;stereo=1;sprop-stereo=1"

// audioStreamID is the MediaStream of the audio track. It differs from the
// video's, so the browser does not delay the video to keep lip sync; the
// page aligns the audio to the video itself.
const audioStreamID = "blikvmd-audio"

type audioState struct {
	mu       sync.Mutex
	track    *webrtc.TrackLocalStaticRTP
	listener *audio.Listener
	stop     chan struct{}
	done     chan struct{}
	window   []audioSample
	clock    AudioClock
}

// AudioClock maps the audio track's RTP timestamps to capture times: the
// packet with timestamp RTP was captured at Capture. The RTP timestamps
// count samples, so they drift slowly against the capture times; the page
// reads this mapping (in the video socket's stats) to know the capture
// time of what it plays.
type AudioClock struct {
	RTP       uint32 `json:"rtp"`
	CaptureUs int64  `json:"capture_us"`
}

type audioSample struct {
	t     time.Time
	bytes int
}

// offersAudio reports whether the offer has an audio section that is not
// rejected.
func offersAudio(offer string) bool {
	for _, l := range strings.Split(offer, "\n") {
		l = strings.TrimSpace(l)
		if strings.HasPrefix(l, "m=audio ") && !strings.HasPrefix(l, "m=audio 0 ") {
			return true
		}
	}
	return false
}

// addAudio adds the Opus track if audio is on and the offer wants audio.
func (c *Session) addAudio(offer string) error {
	if !c.s.cfg.Audio || !offersAudio(offer) {
		return nil
	}
	tr, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2, SDPFmtpLine: opusFmtp}, "audio", audioStreamID)
	if err != nil {
		return err
	}
	sender, err := c.pc.AddTrack(tr)
	if err != nil {
		return err
	}
	c.audio.track = tr
	go func() {
		for {
			if _, _, err := sender.ReadRTCP(); err != nil {
				return
			}
		}
	}()
	return nil
}

// HasAudio reports whether the session has an audio track.
func (c *Session) HasAudio() bool { return c.audio.track != nil }

// ErrNoAudioTrack is returned by StartAudio when the session has no audio
// track.
var ErrNoAudioTrack = errors.New("the WebRTC session has no audio track")

// ErrClosed is returned by StartAudio after the session closed.
var ErrClosed = errors.New("the WebRTC session is closed")

// AudioRTPTimestamp is the RTP timestamp of audio captured at t: the
// capture time at 48 kHz, modulo 2^32, like RTPTimestamp for video.
func AudioRTPTimestamp(t time.Time) uint32 { return uint32(clock.Micros(t) * 48 / 1000) } //nolint:gosec // modulo 2^32 on purpose

// StartAudio sends the hub's Opus packets on the audio track at bitrate
// bit/s (0 for the default) until StopAudio.
func (c *Session) StartAudio(hub *audio.Hub, bitrate int) error {
	if c.audio.track == nil {
		return ErrNoAudioTrack
	}
	select {
	case <-c.done:
		return ErrClosed
	default:
	}
	c.stopAudio()
	l, err := hub.Join(audio.Opus, bitrate)
	if err != nil {
		return err
	}
	a := &c.audio
	a.mu.Lock()
	a.listener, a.stop, a.done = l, make(chan struct{}), make(chan struct{})
	stop, done := a.stop, a.done
	a.mu.Unlock()
	go c.sendAudio(l, stop, done)
	return nil
}

// SetAudioBitrate changes the requested Opus rate.
func (c *Session) SetAudioBitrate(bps int) {
	c.audio.mu.Lock()
	defer c.audio.mu.Unlock()
	if c.audio.listener != nil {
		c.audio.listener.SetBitrate(bps)
	}
}

// StopAudio stops sending audio.
func (c *Session) StopAudio() { c.stopAudio() }

func (c *Session) stopAudio() {
	a := &c.audio
	a.mu.Lock()
	l, stop, done := a.listener, a.stop, a.done
	a.listener, a.stop, a.done, a.window = nil, nil, nil, nil
	a.mu.Unlock()
	if l == nil {
		return
	}
	l.Close()
	close(stop)
	<-done
}

func (c *Session) sendAudio(l *audio.Listener, stop, done chan struct{}) {
	defer close(done)
	defer l.Close()
	seq := uint16(randutil.NewMathRandomGenerator().Intn(1 << 16)) //nolint:gosec // Intn(1<<16) is in [0,65535]
	var ts rtpClock
	for {
		var p *audio.Packet
		select {
		case <-stop:
			return
		case <-c.done:
			return
		case p = <-l.C():
		}
		stamp, jump := ts.next(p)
		pkt := &rtp.Packet{Header: rtp.Header{Version: 2, Marker: jump, SequenceNumber: seq, Timestamp: stamp}, Payload: p.Data}
		seq++
		if err := c.audio.track.WriteRTP(pkt); err != nil {
			c.s.log.Debug("webrtc audio write", "err", err)
			continue
		}
		now := time.Now()
		c.audio.mu.Lock()
		c.audio.clock = AudioClock{RTP: stamp, CaptureUs: clock.Micros(p.Capture)}
		c.audio.window = append(c.audio.window, audioSample{now, len(p.Data) + 60})
		for len(c.audio.window) > 1 && now.Sub(c.audio.window[0].t) > time.Second {
			c.audio.window = c.audio.window[1:]
		}
		c.audio.mu.Unlock()
	}
}

// rtpClock gives each packet its RTP timestamp. The timestamps advance by
// exactly the samples sent, as RFC 3550 asks: a receiver's jitter buffer
// takes any other step for lost or overlapping audio, and stretches or
// conceals to cover it, which sounds like crackling. Capture times jitter
// by the driver's timestamp granularity and drift against the sample
// clock, so the timestamps are not derived from them packet by packet;
// they start from the capture time and follow lost packets (sequence
// gaps). A new capture run, or a drift of more than rtpResync from the
// capture time, starts them again from the capture time, with the marker
// bit set.
type rtpClock struct {
	started bool
	ts      uint32
	seq     uint64
	samples int
}

const rtpResync = 2 * time.Second

func (r *rtpClock) next(p *audio.Packet) (uint32, bool) {
	want := AudioRTPTimestamp(p.Capture)
	if r.started && p.Seq > r.seq {
		ts := r.ts + uint32(p.Seq-r.seq)*uint32(r.samples)                                             //nolint:gosec // RTP timestamps count modulo 2^32
		if d := time.Duration(int32(want-ts)) * time.Second / 48000; d < rtpResync && d > -rtpResync { //nolint:gosec // signed distance modulo 2^32
			r.ts, r.seq, r.samples = ts, p.Seq, p.Samples
			return ts, p.Gap
		}
	}
	r.started, r.ts, r.seq, r.samples = true, want, p.Seq, p.Samples
	return want, true
}

// AudioClock returns the newest RTP timestamp of the audio track and its
// capture time, or false before the first packet.
func (c *Session) AudioClock() (AudioClock, bool) {
	c.audio.mu.Lock()
	defer c.audio.mu.Unlock()
	return c.audio.clock, c.audio.clock.CaptureUs != 0
}

// audioRate is the audio's share of the link in bit/s over the last
// second, with about 60 bytes of IP, UDP, RTP and SRTP overhead per
// packet. The video's limit leaves room for it.
func (c *Session) audioRate(now time.Time) int {
	c.audio.mu.Lock()
	defer c.audio.mu.Unlock()
	bytes := 0
	for _, s := range c.audio.window {
		if now.Sub(s.t) <= time.Second {
			bytes += s.bytes
		}
	}
	return bytes * 8
}
