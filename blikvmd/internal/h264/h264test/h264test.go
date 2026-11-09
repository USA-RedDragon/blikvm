// Package h264test decodes H.264 streams with ffmpeg for tests.
package h264test

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// FFmpeg returns the ffmpeg path or skips the test.
func FFmpeg(t testing.TB) string {
	t.Helper()
	p, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	return p
}

// Frame is one decoded 4:2:0 picture at the cropped size.
type Frame struct {
	Y, Cb, Cr []byte
}

// Decode decodes an Annex B stream with ffmpeg, treating every decoder
// warning as an error, and returns the pictures in output order.
func Decode(t testing.TB, stream []byte, width, height int) []Frame {
	t.Helper()
	ff := FFmpeg(t)
	dir := t.TempDir()
	in := filepath.Join(dir, "in.h264")
	out := filepath.Join(dir, "out.yuv")
	if err := os.WriteFile(in, stream, 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), ff, "-hide_banner", "-nostdin", "-loglevel", "warning", "-threads", "1",
		"-err_detect", "explode", "-xerror", "-f", "h264", "-i", in,
		"-fps_mode", "passthrough", "-c:v", "rawvideo", "-f", "rawvideo", out)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil || stderr.Len() > 0 {
		t.Fatalf("ffmpeg decode: %v\n%s", err, stderr.String())
	}
	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	size := width * height * 3 / 2
	if len(raw)%size != 0 {
		t.Fatalf("decoded %d bytes, not a multiple of %d", len(raw), size)
	}
	var frames []Frame
	for o := 0; o < len(raw); o += size {
		f := raw[o : o+size]
		frames = append(frames, Frame{Y: f[:width*height], Cb: f[width*height : width*height*5/4], Cr: f[width*height*5/4:]})
	}
	return frames
}

// TraceHeaders runs ffmpeg's trace_headers bitstream filter and returns
// its log, one syntax element per line.
func TraceHeaders(t testing.TB, stream []byte) string {
	t.Helper()
	ff := FFmpeg(t)
	in := filepath.Join(t.TempDir(), "in.h264")
	if err := os.WriteFile(in, stream, 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), ff, "-hide_banner", "-nostdin", "-loglevel", "trace", "-f", "h264", "-i", in,
		"-c:v", "copy", "-bsf:v", "trace_headers", "-f", "null", "-")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("ffmpeg trace_headers: %v\n%s", err, stderr.String())
	}
	return stderr.String()
}

// Probe returns ffprobe's stream fields as key=value lines.
func Probe(t testing.TB, stream []byte) map[string]string {
	t.Helper()
	FFmpeg(t)
	fp, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe not installed")
	}
	in := filepath.Join(t.TempDir(), "in.h264")
	if err := os.WriteFile(in, stream, 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.CommandContext(t.Context(), fp, "-v", "error", "-f", "h264", "-show_streams", "-of", "flat=s=_:h=0", in).Output()
	if err != nil {
		t.Fatalf("ffprobe: %v", err)
	}
	m := map[string]string{}
	for _, l := range strings.Split(string(out), "\n") {
		k, v, ok := strings.Cut(l, "=")
		if ok {
			m[strings.TrimPrefix(k, "stream_0_")] = strings.Trim(v, "\"")
		}
	}
	return m
}

// JPEG returns a baseline JPEG of a w x h gradient with a white box whose
// position depends on variant.
// t may be nil, in which case an encoding error panics.
func JPEG(t testing.TB, w, h, variant int) []byte {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{byte(x * 4), byte(y * 4), byte((x + y) * 2), 255})
		}
	}
	for y := 8; y < 24 && y < h; y++ {
		for x := variant * 8; x < variant*8+12 && x < w; x++ {
			img.Set(x, y, color.RGBA{255, 255, 255, 255})
		}
	}
	var b bytes.Buffer
	if err := jpeg.Encode(&b, img, &jpeg.Options{Quality: 90}); err != nil {
		if t == nil {
			panic(err)
		}
		t.Fatal(err)
	}
	return b.Bytes()
}
