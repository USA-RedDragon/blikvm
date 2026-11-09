package rtc

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/USA-RedDragon/blikvm/blikvmd/internal/audio"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/h264"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/h264enc"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/ve"
	"github.com/pion/interceptor"
	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
	"github.com/thesyncim/gopus"
)

type audioClient struct {
	pc      *webrtc.PeerConnection
	pkts    chan *rtp.Packet
	streams chan string
}

func newAudioClient(t *testing.T) *audioClient {
	me := &webrtc.MediaEngine{}
	if err := me.RegisterCodec(webrtc.RTPCodecParameters{
		RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264, ClockRate: 90000,
			SDPFmtpLine: "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=4d001f"},
		PayloadType: 96,
	}, webrtc.RTPCodecTypeVideo); err != nil {
		t.Fatal(err)
	}
	if err := me.RegisterCodec(webrtc.RTPCodecParameters{
		RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2, SDPFmtpLine: "minptime=10;useinbandfec=1"},
		PayloadType:        109,
	}, webrtc.RTPCodecTypeAudio); err != nil {
		t.Fatal(err)
	}
	reg := &interceptor.Registry{}
	if err := webrtc.ConfigureRTCPReports(reg); err != nil {
		t.Fatal(err)
	}
	se := webrtc.SettingEngine{}
	se.SetIncludeLoopbackCandidate(true)
	se.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
	pc, err := webrtc.NewAPI(webrtc.WithMediaEngine(me), webrtc.WithInterceptorRegistry(reg), webrtc.WithSettingEngine(se)).
		NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pc.Close() })
	c := &audioClient{pc: pc, pkts: make(chan *rtp.Packet, 1000), streams: make(chan string, 2)}
	for _, k := range []webrtc.RTPCodecType{webrtc.RTPCodecTypeVideo, webrtc.RTPCodecTypeAudio} {
		if _, err := pc.AddTransceiverFromKind(k, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly}); err != nil {
			t.Fatal(err)
		}
	}
	pc.OnTrack(func(tr *webrtc.TrackRemote, rcv *webrtc.RTPReceiver) {
		go drainRTCP(rcv)
		if tr.Kind() != webrtc.RTPCodecTypeAudio {
			for {
				if _, _, err := tr.ReadRTP(); err != nil {
					return
				}
			}
		}
		c.streams <- tr.StreamID()
		for {
			p, _, err := tr.ReadRTP()
			if err != nil {
				return
			}
			c.pkts <- p
		}
	})
	return c
}

func (c *audioClient) offer(t *testing.T) string {
	o, err := c.pc.CreateOffer(nil)
	if err != nil {
		t.Fatal(err)
	}
	done := webrtc.GatheringCompletePromise(c.pc)
	if err := c.pc.SetLocalDescription(o); err != nil {
		t.Fatal(err)
	}
	<-done
	return c.pc.LocalDescription().SDP
}

func TestWebRTCAudio(t *testing.T) {
	src := &source{subs: make(chan *sub, 4)}
	hub := h264enc.NewHub(src.open, func() (ve.Engine, error) { return ve.NewSoft(), nil },
		h264enc.Options{Entropy: h264.CABAC, Queue: 64}, quiet())
	// The capture times jitter by 1 ms and the sample clock runs 746 ppm
	// fast, as on the board; the RTP timestamps must still step by exactly
	// one packet's samples.
	ahub := audio.NewHub(func() (audio.Source, error) {
		f := audio.NewFakeSource()
		f.Jitter, f.PPM = time.Millisecond, 746
		return f, nil
	}, audio.NewOpus,
		audio.Options{IdleStop: 50 * time.Millisecond}, quiet())
	srv, err := New(Config{Loopback: true, Log: quiet(), Audio: true})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	c := newAudioClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	sess, answer, err := srv.Answer(ctx, c.offer(t), Hubs{Main: hub}, Rates{})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	if !sess.HasAudio() || !strings.Contains(answer, "opus/48000/2") {
		t.Fatalf("no Opus in the answer:\n%s", answer)
	}
	if err := c.pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: answer}); err != nil {
		t.Fatal(err)
	}
	if err := sess.StartAudio(ahub, 64000); err != nil {
		t.Fatal(err)
	}
	dec, err := gopus.NewDecoder(gopus.DefaultDecoderConfig(48000, 2))
	if err != nil {
		t.Fatal(err)
	}
	pcm := make([]int16, 5760*2)
	var last *rtp.Packet
	for i := range 50 {
		var p *rtp.Packet
		select {
		case p = <-c.pkts:
		case <-time.After(10 * time.Second):
			t.Fatalf("received %d audio packets", i)
		}
		if p.Payload[0]&0x04 == 0 {
			t.Fatalf("packet %d is mono (TOC %#x)", i, p.Payload[0])
		}
		if n, err := dec.DecodeInt16(p.Payload, pcm); err != nil || n != 480 {
			t.Fatalf("packet %d decodes to %d samples: %v", i, n, err)
		}
		now := AudioRTPTimestamp(time.Now())
		if d := int32(now - p.Timestamp); d < 0 || d > 48000 {
			t.Fatalf("RTP timestamp %d ticks from now", d)
		}
		if last != nil && (p.Timestamp-last.Timestamp != 480 || p.SequenceNumber != last.SequenceNumber+1) {
			t.Fatalf("packet %d: ts step %d seq step %d", i, p.Timestamp-last.Timestamp, p.SequenceNumber-last.SequenceNumber)
		}
		last = p
	}
	if ck, ok := sess.AudioClock(); !ok || int32(ck.RTP-last.Timestamp) < -48000 || int32(ck.RTP-last.Timestamp) > 48000 {
		t.Fatalf("audio clock %+v, last timestamp %d", ck, last.Timestamp)
	}
	if id := <-c.streams; id != audioStreamID {
		t.Fatalf("audio stream id %q", id)
	}
	if s := ahub.Stats(); s.Bitrate != 64000 || !s.Running {
		t.Fatalf("hub %+v", s)
	}
	sess.StopAudio()
	deadline := time.Now().Add(5 * time.Second)
	for ahub.Stats().Running {
		if time.Now().After(deadline) {
			t.Fatal("capture runs after StopAudio")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestWebRTCAudioOff(t *testing.T) {
	hub := h264enc.NewHub(func() h264enc.FrameSub { return nil }, nil, h264enc.Options{}, quiet())
	srv, err := New(Config{Loopback: true, Log: quiet()})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	c := newAudioClient(t)
	sess, _, err := srv.Answer(context.Background(), c.offer(t), Hubs{Main: hub}, Rates{})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	if sess.HasAudio() || !errors.Is(sess.StartAudio(nil, 0), ErrNoAudioTrack) {
		t.Fatal("audio track without Config.Audio")
	}
}

func TestOffersAudio(t *testing.T) {
	if !offersAudio("v=0\r\nm=audio 9 UDP/TLS/RTP/SAVPF 111\r\n") || offersAudio("m=audio 0 UDP/TLS/RTP/SAVPF 111\r\n") || offersAudio("m=video 9 x\r\n") {
		t.Fatal("offersAudio")
	}
}

func TestRTPClock(t *testing.T) {
	t0 := time.Unix(1_800_000_000, 0)
	var r rtpClock
	pk := func(seq uint64, ms float64, gap bool) *audio.Packet {
		return &audio.Packet{Seq: seq, Samples: 480, Gap: gap, Capture: t0.Add(time.Duration(ms * float64(time.Millisecond)))}
	}
	ts0, m := r.next(pk(1, 0, false))
	if !m || ts0 != AudioRTPTimestamp(t0) {
		t.Fatal("first packet")
	}
	// Jittered capture times do not move the timestamps.
	for i, ms := range []float64{10.4, 19.3, 30.9, 39.6} {
		ts, m := r.next(pk(uint64(i+2), ms, false))
		if m || ts != ts0+uint32(480*(i+1)) {
			t.Fatalf("packet %d: ts %d marker %v", i+2, ts-ts0, m)
		}
	}
	// A lost packet advances them by its samples.
	if ts, m := r.next(pk(7, 60, true)); !m || ts != ts0+480*6 {
		t.Fatalf("after a gap: ts %d marker %v", ts-ts0, m)
	}
	// A new capture run starts from its capture time.
	if ts, m := r.next(pk(1, 5000, false)); !m || ts != AudioRTPTimestamp(t0.Add(5*time.Second)) {
		t.Fatalf("new run: ts %d marker %v", ts-ts0, m)
	}
	// Drift beyond rtpResync starts again from the capture time.
	r2 := rtpClock{}
	r2.next(pk(1, 0, false))
	if ts, m := r2.next(pk(2, 3010, false)); !m || ts != AudioRTPTimestamp(t0.Add(3010*time.Millisecond)) {
		t.Fatalf("drift: ts %d marker %v", ts-ts0, m)
	}
}

func TestStartAudioAfterClose(t *testing.T) {
	src := &source{subs: make(chan *sub, 4)}
	hub := h264enc.NewHub(src.open, func() (ve.Engine, error) { return ve.NewSoft(), nil },
		h264enc.Options{Entropy: h264.CABAC, Queue: 64}, quiet())
	ahub := audio.NewHub(func() (audio.Source, error) { return audio.NewFakeSource(), nil }, audio.NewOpus,
		audio.Options{IdleStop: 50 * time.Millisecond}, quiet())
	srv, err := New(Config{Loopback: true, Log: quiet(), Audio: true})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	c := newAudioClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	sess, _, err := srv.Answer(ctx, c.offer(t), Hubs{Main: hub}, Rates{})
	if err != nil {
		t.Fatal(err)
	}
	sess.Close()
	if err := sess.StartAudio(ahub, 0); !errors.Is(err, ErrClosed) {
		t.Fatalf("StartAudio on a closed session: %v", err)
	}
	sess.Close()
	if s := ahub.Stats(); s.Listeners != 0 {
		t.Fatalf("listener leaked: %+v", s)
	}
}
