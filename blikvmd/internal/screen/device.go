//go:build linux

package screen

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	fbioGetVScreenInfo = 0x4600
	fbioGetFScreenInfo = 0x4602
	fbioBlank          = 0x4611
	fbBlankUnblank     = 0
	fbBlankPowerdown   = 4
)

// FB is a 16 bpp Linux framebuffer.
type FB struct {
	f            *os.File
	w, h, stride int
	backlight    string
	blMax        string
	blInitial    string
	blPct        int
}

// OpenFB opens a framebuffer device and the backlight sysfs directory.
func OpenFB(path, backlight string) (*FB, error) {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return nil, err
	}
	var vinfo [160]byte
	var finfo [80]byte
	if err := ioctl(f, fbioGetVScreenInfo, unsafe.Pointer(&vinfo[0])); err != nil {
		f.Close()
		return nil, fmt.Errorf("%s: FBIOGET_VSCREENINFO: %w", path, err)
	}
	if err := ioctl(f, fbioGetFScreenInfo, unsafe.Pointer(&finfo[0])); err != nil {
		f.Close()
		return nil, fmt.Errorf("%s: FBIOGET_FSCREENINFO: %w", path, err)
	}
	le := binary.LittleEndian
	fb := &FB{f: f, w: int(le.Uint32(vinfo[0:])), h: int(le.Uint32(vinfo[4:])), stride: int(le.Uint32(finfo[48:])), backlight: backlight}
	if bpp := le.Uint32(vinfo[24:]); bpp != 16 {
		f.Close()
		return nil, fmt.Errorf("%s: %d bpp, want 16", path, bpp)
	}
	// With no framebuffer console nothing has enabled the DRM pipe yet; a
	// powerdown then unblank cycle makes the fbdev emulation turn it on.
	for _, mode := range []uintptr{fbBlankPowerdown, fbBlankUnblank} {
		if _, _, e := unix.Syscall(unix.SYS_IOCTL, f.Fd(), fbioBlank, mode); e != 0 {
			f.Close()
			return nil, fmt.Errorf("%s: FBIOBLANK %d: %w", path, mode, e)
		}
	}
	if backlight != "" {
		fb.blMax = readTrim(filepath.Join(backlight, "max_brightness"))
		fb.blInitial = readTrim(filepath.Join(backlight, "brightness"))
		if fb.blMax == "" {
			fb.blMax = "1"
		}
	}
	return fb, nil
}

func readTrim(p string) string {
	b, err := os.ReadFile(p)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func ioctl(f *os.File, req uintptr, arg unsafe.Pointer) error {
	_, _, e := unix.Syscall(unix.SYS_IOCTL, f.Fd(), req, uintptr(arg))
	if e != 0 {
		return e
	}
	return nil
}

// Size implements Panel.
func (fb *FB) Size() (int, int, int) { return fb.w, fb.h, fb.stride }

// Write implements Panel.
func (fb *FB) Write(frame []byte) error {
	_, err := fb.f.WriteAt(frame, 0)
	return err
}

// SetBacklight implements Panel.
func (fb *FB) SetBacklight(on bool) error {
	if fb.backlight == "" {
		return nil
	}
	v := "0"
	if on {
		v = fb.blOn()
	}
	return os.WriteFile(filepath.Join(fb.backlight, "brightness"), []byte(v), 0)
}

// Backlight returns the current brightness value.
func (fb *FB) Backlight() string { return readTrim(filepath.Join(fb.backlight, "brightness")) }

// Close restores the backlight to its value at open and closes the device.
func (fb *FB) Close() error {
	if fb.backlight != "" && fb.blInitial != "" {
		_ = os.WriteFile(filepath.Join(fb.backlight, "brightness"), []byte(fb.blInitial), 0)
	}
	return fb.f.Close()
}

// HasKey parses a sysfs "capabilities/key" bitmap and reports whether code is set.
func HasKey(bitmap string, code int) bool {
	words := strings.Fields(bitmap)
	idx := code / 64
	if idx >= len(words) {
		return false
	}
	w, err := strconv.ParseUint(words[len(words)-1-idx], 16, 64)
	if err != nil {
		return false
	}
	return w&(1<<(code%64)) != 0
}

// FindButton returns the event device that can send KEY_DISPLAYTOGGLE.
func FindButton() (string, error) {
	evs, _ := filepath.Glob("/sys/class/input/event*")
	sort.Strings(evs)
	for _, e := range evs {
		if HasKey(readTrim(filepath.Join(e, "device", "capabilities", "key")), KeyDisplayToggle) {
			return filepath.Join("/dev/input", filepath.Base(e)), nil
		}
	}
	return "", errors.New("no input device with KEY_DISPLAYTOGGLE")
}

// WatchButtons calls fn for each press (down) and release of a key on the
// event device until ctx ends. Auto-repeat events are skipped.
func WatchButtons(ctx context.Context, path string, fn func(code int, down bool)) error {
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	go func() {
		<-ctx.Done()
		f.Close()
	}()
	buf := make([]byte, 24*16)
	for {
		n, err := f.Read(buf)
		if err != nil {
			if ctx.Err() != nil {
				return nil //nolint:nilerr // the read failed because ctx ended and closed the file, which is a normal stop
			}
			return err
		}
		for o := 0; o+24 <= n; o += 24 {
			typ := binary.LittleEndian.Uint16(buf[o+16:])
			c := binary.LittleEndian.Uint16(buf[o+18:])
			val := binary.LittleEndian.Uint32(buf[o+20:])
			if typ == 1 && (val == 0 || val == 1) {
				fn(int(c), val == 1)
			}
		}
	}
}

// SetBrightness sets the backlight level used when the screen is on, in
// percent of the maximum.
func (fb *FB) SetBrightness(pct int) { fb.blPct = pct }

func (fb *FB) blOn() string {
	if fb.blPct <= 0 || fb.blPct >= 100 {
		return fb.blMax
	}
	m, err := strconv.Atoi(fb.blMax)
	if err != nil || m <= 0 {
		return fb.blMax
	}
	return strconv.Itoa(max(1, m*fb.blPct/100))
}
