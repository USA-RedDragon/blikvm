package audio

import (
	"encoding/binary"
	"fmt"
	"math"
	"os"
	"testing"
	"time"
)

// benchPCM is the benchmark input: the raw 48 kHz stereo S16LE file named
// by BLIKVMD_OPUS_BENCH_PCM, or 10 s of a synthetic chord with noise.
func benchPCM(b *testing.B) []int16 {
	if p := os.Getenv("BLIKVMD_OPUS_BENCH_PCM"); p != "" {
		raw, err := os.ReadFile(p)
		if err != nil {
			b.Fatal(err)
		}
		pcm := make([]int16, len(raw)/2)
		for i := range pcm {
			pcm[i] = int16(binary.LittleEndian.Uint16(raw[2*i:]))
		}
		return pcm
	}
	pcm := make([]int16, 48000*10*2)
	seed := uint32(1)
	for i := 0; i < len(pcm)/2; i++ {
		t := float64(i) / 48000
		v := 0.2*math.Sin(2*math.Pi*220*t) + 0.15*math.Sin(2*math.Pi*277*t) + 0.1*math.Sin(2*math.Pi*330*t*(1+0.01*math.Sin(t)))
		seed = seed*1664525 + 1013904223
		v += 0.02 * (float64(seed>>16)/32768 - 1)
		pcm[2*i] = int16(v * 32767)
		pcm[2*i+1] = int16(v * 0.8 * 32767)
	}
	return pcm
}

// BenchmarkOpus reports the share of one CPU core the encoder takes for
// real-time audio ("core%") at the settings blikvmd may use. On the board:
// ./audio.test -test.run='^$' -test.bench=Opus -test.benchtime=20s
func BenchmarkOpus(b *testing.B) {
	pcm := benchPCM(b)
	b.Logf("encoder %s", OpusLibrary)
	for _, c := range []struct {
		bitrate, cx int
		frame       time.Duration
	}{
		{128000, 10, 10 * time.Millisecond},
		{128000, 5, 10 * time.Millisecond},
		{128000, 10, 20 * time.Millisecond},
		{48000, 10, 10 * time.Millisecond},
		{128000, 10, 5 * time.Millisecond},
	} {
		b.Run(fmt.Sprintf("%dk_%v_cx%d", c.bitrate/1000, c.frame, c.cx), func(b *testing.B) {
			o := Options{Bitrate: c.bitrate, Complexity: c.cx, Frame: c.frame}
			o.defaults()
			e, err := NewOpus(o)
			if err != nil {
				b.Fatal(err)
			}
			n := o.FrameSamples() * 2
			out := make([]byte, 1500)
			off, bytes := 0, 0
			b.ResetTimer()
			for b.Loop() {
				if off+n > len(pcm) {
					off = 0
				}
				k, err := e.Encode(pcm[off:off+n], out)
				if err != nil {
					b.Fatal(err)
				}
				bytes += k
				off += n
			}
			per := b.Elapsed().Seconds() / float64(b.N)
			b.ReportMetric(per/c.frame.Seconds()*100, "core%")
			b.ReportMetric(float64(bytes*8)/(float64(b.N)*c.frame.Seconds())/1000, "kbit/s")
		})
	}
}
