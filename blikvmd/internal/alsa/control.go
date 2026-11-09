package alsa

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unsafe"

	"golang.org/x/sys/unix"
)

type elemID struct {
	Numid     uint32
	Iface     int32
	Device    uint32
	Subdevice uint32
	Name      [44]byte
	Index     uint32
}

type elemList struct {
	Offset   uint32
	Space    uint32
	Used     uint32
	Count    uint32
	Pids     unsafe.Pointer
	Reserved [50]byte
	_        [6]byte
}

type elemInfo struct {
	ID       elemID
	Type     int32
	Access   uint32
	Count    uint32
	Owner    int32
	Value    [128]byte
	Reserved [64]byte
}

type elemValue struct {
	ID       elemID
	Indirect uint32
	_        uint32
	Value    [128]int64
	Reserved [128]byte
}

const (
	ifaceMixer      = 2
	elemTypeBoolean = 1
	accessWrite     = 1 << 1
)

//nolint:gochecknoglobals // ioctl request numbers built by ioc from the struct sizes; TestLayout pins them
var (
	ctlElemList  = ioc(iocRead|iocWrite, 'U', 0x10, unsafe.Sizeof(elemList{}))
	ctlElemInfo  = ioc(iocRead|iocWrite, 'U', 0x11, unsafe.Sizeof(elemInfo{}))
	ctlElemRead  = ioc(iocRead|iocWrite, 'U', 0x12, unsafe.Sizeof(elemValue{}))
	ctlElemWrite = ioc(iocRead|iocWrite, 'U', 0x13, unsafe.Sizeof(elemValue{}))
)

// EnableCaptureSwitches turns on every writable boolean mixer control of
// the card whose name ends in "Capture Switch" (a UAC feature unit's mute,
// inverted). It returns the names of the controls it changed.
func EnableCaptureSwitches(ctlPath string) ([]string, error) {
	fd, err := unix.Open(ctlPath, unix.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", ctlPath, err)
	}
	d := fdDevice(fd)
	defer d.close()
	return enableCaptureSwitches(d)
}

func enableCaptureSwitches(d device) ([]string, error) {
	var l elemList
	if err := d.ioctl(ctlElemList, unsafe.Pointer(&l)); err != nil {
		return nil, fmt.Errorf("list controls: %w", err)
	}
	if l.Count == 0 {
		return nil, nil
	}
	ids := make([]elemID, l.Count)
	l = elemList{Space: l.Count, Pids: unsafe.Pointer(&ids[0])}
	if err := d.ioctl(ctlElemList, unsafe.Pointer(&l)); err != nil {
		return nil, fmt.Errorf("list controls: %w", err)
	}
	var changed []string
	for _, id := range ids[:l.Used] {
		name := string(bytes.TrimRight(id.Name[:], "\x00"))
		if id.Iface != ifaceMixer || !strings.HasSuffix(name, "Capture Switch") {
			continue
		}
		info := elemInfo{ID: elemID{Numid: id.Numid}}
		if err := d.ioctl(ctlElemInfo, unsafe.Pointer(&info)); err != nil {
			return changed, fmt.Errorf("%s: %w", name, err)
		}
		if info.Type != elemTypeBoolean || info.Access&accessWrite == 0 || info.Count == 0 || info.Count > 128 {
			continue
		}
		v := elemValue{ID: elemID{Numid: id.Numid}}
		if err := d.ioctl(ctlElemRead, unsafe.Pointer(&v)); err != nil {
			return changed, fmt.Errorf("read %s: %w", name, err)
		}
		off := false
		for i := range info.Count {
			if v.Value[i] == 0 {
				off = true
				v.Value[i] = 1
			}
		}
		if !off {
			continue
		}
		v.ID = elemID{Numid: id.Numid}
		if err := d.ioctl(ctlElemWrite, unsafe.Pointer(&v)); err != nil {
			return changed, fmt.Errorf("write %s: %w", name, err)
		}
		changed = append(changed, name)
	}
	return changed, nil
}

// Card is a sound card found by FindCard.
type Card struct {
	Index int
	ID    string
	// USBID is "vendor:product" for USB cards.
	USBID string
	// USBDevice is the sysfs path of the USB device the card belongs to.
	USBDevice string
}

// Capture returns the path of the card's first capture PCM node.
func (c Card) Capture() string { return fmt.Sprintf("/dev/snd/pcmC%dD0c", c.Index) }

// Control returns the path of the card's control node.
func (c Card) Control() string { return fmt.Sprintf("/dev/snd/controlC%d", c.Index) }

// Cards lists the sound cards under root ("/" on a real system).
func Cards(root string) ([]Card, error) {
	dirs, err := filepath.Glob(filepath.Join(root, "proc/asound/card[0-9]*"))
	if err != nil {
		return nil, err
	}
	var cards []Card
	for _, d := range dirs {
		n, err := strconv.Atoi(strings.TrimPrefix(filepath.Base(d), "card"))
		if err != nil {
			continue
		}
		c := Card{Index: n, ID: readTrim(filepath.Join(d, "id")), USBID: readTrim(filepath.Join(d, "usbid"))}
		if p, err := filepath.EvalSymlinks(filepath.Join(root, "sys/class/sound", filepath.Base(d), "device")); err == nil {
			c.USBDevice = filepath.Dir(p)
		}
		cards = append(cards, c)
	}
	return cards, nil
}

func readTrim(p string) string {
	b, err := os.ReadFile(p)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// FindCard returns the card with the given USB ID. If several match, it
// prefers the one on the same USB device as the V4L2 node video (for
// example "/dev/video0"), so the audio comes from the same capture chip.
func FindCard(root, usbID, video string) (Card, error) {
	cards, err := Cards(root)
	if err != nil {
		return Card{}, err
	}
	var videoUSB string
	if video != "" {
		if p, err := filepath.EvalSymlinks(filepath.Join(root, "sys/class/video4linux", filepath.Base(video), "device")); err == nil {
			videoUSB = filepath.Dir(p)
		}
	}
	var found []Card
	for _, c := range cards {
		if strings.EqualFold(c.USBID, usbID) {
			found = append(found, c)
		}
	}
	for _, c := range found {
		if videoUSB != "" && c.USBDevice == videoUSB {
			return c, nil
		}
	}
	if len(found) > 0 {
		return found[0], nil
	}
	return Card{}, fmt.Errorf("no sound card with USB ID %s", usbID)
}
