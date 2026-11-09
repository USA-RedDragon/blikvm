package v4l2

import (
	"strings"
	"testing"
	"time"
	"unsafe"
)

func TestStructLayout(t *testing.T) {
	cases := []struct {
		name string
		got  uintptr
		want uintptr
	}{
		{"v4l2_capability", unsafe.Sizeof(capability{}), 104},
		{"v4l2_fmtdesc", unsafe.Sizeof(fmtdesc{}), 64},
		{"v4l2_frmsizeenum", unsafe.Sizeof(frmsizeenum{}), 44},
		{"v4l2_frmivalenum", unsafe.Sizeof(frmivalenum{}), 52},
		{"v4l2_format", unsafe.Sizeof(format{}), 208},
		{"v4l2_streamparm", unsafe.Sizeof(streamParm{}), 204},
		{"v4l2_requestbuffers", unsafe.Sizeof(requestBuffers{}), 20},
		{"v4l2_buffer", unsafe.Sizeof(buffer{}), 88},
		{"v4l2_buffer.timestamp", unsafe.Offsetof(buffer{}.Sec), 24},
		{"v4l2_buffer.sequence", unsafe.Offsetof(buffer{}.Sequence), 56},
		{"v4l2_buffer.m", unsafe.Offsetof(buffer{}.Offset), 64},
		{"v4l2_buffer.length", unsafe.Offsetof(buffer{}.Length), 72},
	}
	for _, c := range cases {
		if c.got != c.want {
			t.Errorf("%s: size/offset %d, want %d", c.name, c.got, c.want)
		}
	}
}

func TestIoctlNumbers(t *testing.T) {
	want := map[string][2]uintptr{
		"QUERYCAP":       {vidiocQuerycap, 0x80685600},
		"S_FMT":          {vidiocSFmt, 0xc0d05605},
		"REQBUFS":        {vidiocReqbufs, 0xc0145608},
		"QUERYBUF":       {vidiocQuerybuf, 0xc0585609},
		"QBUF":           {vidiocQbuf, 0xc058560f},
		"DQBUF":          {vidiocDqbuf, 0xc0585611},
		"STREAMON":       {vidiocStreamon, 0x40045612},
		"STREAMOFF":      {vidiocStreamoff, 0x40045613},
		"S_PARM":         {vidiocSParm, 0xc0cc5616},
		"ENUM_FMT":       {vidiocEnumFmt, 0xc0405602},
		"ENUM_FRAMESIZE": {vidiocEnumFramesize, 0xc02c564a},
		"ENUM_FRAMEIVAL": {vidiocEnumFrameival, 0xc034564b},
	}
	for n, v := range want {
		if v[0] != v[1] {
			t.Errorf("VIDIOC_%s = %#x, want %#x", n, v[0], v[1])
		}
	}
}

func TestCaptureTime(t *testing.T) {
	now := time.Unix(1000, 0)
	mono := 50 * time.Second
	got := CaptureTime(bufFlagTimestampMonotonic, 49, 900000, now, mono)
	if want := now.Add(-100 * time.Millisecond); !got.Equal(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for _, c := range []struct {
		flags     uint32
		sec, usec int64
	}{{0, 49, 0}, {bufFlagTimestampMonotonic, 0, 0}, {bufFlagTimestampMonotonic, 60, 0}, {bufFlagTimestampMonotonic, 1, 0}} {
		if got := CaptureTime(c.flags, c.sec, c.usec, now, mono); !got.Equal(now) {
			t.Errorf("%+v: got %v, want now", c, got)
		}
	}
}

func TestOpenOutOfRange(t *testing.T) {
	path := t.TempDir() + "/missing"
	for _, c := range []struct {
		width, height, fps, nbuf int
		want                     string
	}{
		{-1, 720, 30, 4, "width -1 out of range"},
		{1280, 1 << 32, 30, 4, "height 4294967296 out of range"},
		{1280, 720, -30, 4, "fps -30 out of range"},
		{1280, 720, 30, 1<<32 + 4, "buffers 4294967300 out of range"},
	} {
		if _, err := Open(path, c.width, c.height, c.fps, c.nbuf); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%+v: err %v", c, err)
		}
	}
}
