package jpegq

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/unix"
)

// USBID is the capture chip's USB vendor and product ID.
const USBID = "345F:2131"

// The table port in the chip's XDATA space: a write to portIndex selects an
// entry, a write to portData sets it. Nothing else is ever written.
const (
	portIndex = 0xf826
	portData  = 0xf827
)

// cmdWriteXDATA is the HID feature report command that writes one byte of
// XDATA (RAM and registers). The chip's flash and EEPROM have their own
// commands, which this package never sends.
const cmdWriteXDATA = 0xb6

// FindHIDRaw returns the /dev path of the chip's hidraw node, looking in
// the sysfs class directory under root ("/" on the box).
func FindHIDRaw(root string) (string, error) {
	dir := filepath.Join(root, "sys/class/hidraw")
	ents, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	want := "HID_ID=0003:0000" + strings.Split(USBID, ":")[0] + ":0000" + strings.Split(USBID, ":")[1]
	for _, e := range ents {
		b, err := os.ReadFile(filepath.Join(dir, e.Name(), "device/uevent"))
		if err != nil {
			continue
		}
		for line := range strings.Lines(string(b)) {
			if strings.EqualFold(strings.TrimSpace(line), want) {
				return filepath.Join(root, "dev", e.Name()), nil
			}
		}
	}
	return "", fmt.Errorf("no hidraw node with USB ID %s", USBID)
}

// Port writes bytes to the chip's XDATA space. HIDPort is the real one.
type Port interface {
	WriteXDATA(addr uint16, v byte) error
}

// WriteTables loads t into the table port, entry by entry. It stops early
// when ctx ends, leaving the port with a mix of old and new entries.
func WriteTables(ctx context.Context, p Port, t Tables) error {
	for i, v := range t {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := p.WriteXDATA(portIndex, byte(i)); err != nil {
			return fmt.Errorf("table entry %d: %w", i, err)
		}
		if err := p.WriteXDATA(portData, v); err != nil {
			return fmt.Errorf("table entry %d: %w", i, err)
		}
	}
	return nil
}

// PortCloser is a Port that must be closed.
type PortCloser interface {
	Port
	Close() error
}

// OpenChip opens the chip's HID interface, found under root.
func OpenChip(root string) (PortCloser, error) {
	path, err := FindHIDRaw(root)
	if err != nil {
		return nil, err
	}
	return OpenHIDPort(path)
}

// HIDPort is the chip's HID interface. Each write is one SET_REPORT
// feature request, which takes about 4 ms.
type HIDPort struct{ f *os.File }

// OpenHIDPort opens the hidraw node at path.
func OpenHIDPort(path string) (*HIDPort, error) {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return nil, err
	}
	return &HIDPort{f: f}, nil
}

// Close closes the node.
func (h *HIDPort) Close() error { return h.f.Close() }

// HIDIOCSFEATURE(9): _IOC(_IOC_READ|_IOC_WRITE, 'H', 0x06, 9).
const hidiocsfeature9 = 3<<30 | 9<<16 | 'H'<<8 | 0x06

// WriteXDATA implements Port.
func (h *HIDPort) WriteXDATA(addr uint16, v byte) error {
	if addr != portIndex && addr != portData {
		return errors.New("jpegq: refusing a write outside the table port")
	}
	buf := [9]byte{0, cmdWriteXDATA, byte(addr >> 8), byte(addr & 0xff), v}
	sc, err := h.f.SyscallConn()
	if err != nil {
		return err
	}
	var errno unix.Errno
	if err := sc.Control(func(fd uintptr) {
		_, _, errno = unix.Syscall(unix.SYS_IOCTL, fd, hidiocsfeature9, uintptr(unsafe.Pointer(&buf[0]))) //nolint:gosec // the ioctl reads the 9-byte report from buf
	}); err != nil {
		return err
	}
	if errno != 0 {
		return errno
	}
	return nil
}
