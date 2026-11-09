package audio

import (
	"math"
	"testing"
	"time"

	"github.com/thesyncim/gopus"
)

func TestOpusRoundTrip(t *testing.T) {
	enc, err := NewOpus(Options{Bitrate: 128000})
	if err != nil {
		t.Fatal(err)
	}
	dec, err := gopus.NewDecoder(gopus.DefaultDecoderConfig(48000, 2))
	if err != nil {
		t.Fatal(err)
	}
	pcm := make([]int16, 960)
	out := make([]byte, 1500)
	dpcm := make([]int16, 5760*2)
	var sig, noise float64
	bytes := 0
	const frames = 200
	var hist []int16
	for f := range frames {
		for i := range 480 {
			v := int16(8000 * math.Sin(2*math.Pi*997*float64(f*480+i)/48000))
			pcm[2*i], pcm[2*i+1] = v, v
			hist = append(hist, v)
		}
		n, err := enc.Encode(pcm, out)
		if err != nil {
			t.Fatal(err)
		}
		bytes += n
		k, err := dec.DecodeInt16(out[:n], dpcm)
		if err != nil || k != 480 {
			t.Fatalf("decode %d %v", k, err)
		}
		if f < 10 {
			continue
		}
		for i := range k {
			// The decoder output lags the input by the 2.5 ms look-ahead.
			ref := float64(hist[f*480+i-120])
			sig += ref * ref
			d := float64(dpcm[2*i]) - ref
			noise += d * d
		}
	}
	if snr := 10 * math.Log10(sig/noise); snr < 25 {
		t.Fatalf("SNR %.1f dB", snr)
	}
	rate := float64(bytes*8) / (frames * 0.01)
	if rate < 64000 || rate > 160000 {
		t.Fatalf("rate %.0f bit/s for a 128 kbit/s target", rate)
	}
	if err := enc.SetBitrate(48000); err != nil {
		t.Fatal(err)
	}
}

func TestOpusBadFrame(t *testing.T) {
	if _, err := NewOpus(Options{Frame: 7 * time.Millisecond}); err == nil {
		t.Fatal("7 ms frames accepted")
	}
}
