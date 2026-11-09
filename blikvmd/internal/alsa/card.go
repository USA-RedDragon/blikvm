package alsa

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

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

// FindCard returns the card under root ("/" on a real system) with the
// given USB ID. If several match, it prefers the one on the same USB
// device as the V4L2 node video (for example "/dev/video0"), so the audio
// comes from the same capture chip.
func FindCard(root, usbID, video string) (Card, error) {
	dirs, err := filepath.Glob(filepath.Join(root, "proc/asound/card[0-9]*"))
	if err != nil {
		return Card{}, err
	}
	var videoUSB string
	if video != "" {
		videoUSB = usbDevice(filepath.Join(root, "sys/class/video4linux", filepath.Base(video), "device"))
	}
	var found []Card
	for _, d := range dirs {
		n, err := strconv.Atoi(strings.TrimPrefix(filepath.Base(d), "card"))
		if err != nil || !strings.EqualFold(readTrim(filepath.Join(d, "usbid")), usbID) {
			continue
		}
		c := Card{Index: n, ID: readTrim(filepath.Join(d, "id")), USBID: readTrim(filepath.Join(d, "usbid")),
			USBDevice: usbDevice(filepath.Join(root, "sys/class/sound", filepath.Base(d), "device"))}
		if videoUSB != "" && c.USBDevice == videoUSB {
			return c, nil
		}
		found = append(found, c)
	}
	if len(found) > 0 {
		return found[0], nil
	}
	return Card{}, fmt.Errorf("no sound card with USB ID %s", usbID)
}

// usbDevice returns the USB device directory of a sysfs interface link.
func usbDevice(link string) string {
	p, err := filepath.EvalSymlinks(link)
	if err != nil {
		return ""
	}
	return filepath.Dir(p)
}

func readTrim(p string) string {
	b, _ := os.ReadFile(p)
	return strings.TrimSpace(string(b))
}

// node parses the card and device numbers from the base name of an ALSA
// device node, after it resolves symlinks, with a format such as
// "pcmC%dD%dc".
func node(path, format string, nums ...*int) error {
	name := path
	if p, err := filepath.EvalSymlinks(path); err == nil {
		name = p
	}
	name = filepath.Base(name)
	ptrs, vals := make([]any, len(nums)), make([]any, len(nums))
	for i, n := range nums {
		ptrs[i] = n
	}
	k, err := fmt.Sscanf(name, format, ptrs...)
	for i, n := range nums {
		vals[i] = *n
		if *n < 0 {
			err = fmt.Errorf("negative number")
		}
	}
	if err != nil || k != len(nums) || fmt.Sprintf(format, vals...) != name {
		return fmt.Errorf("%s is not an ALSA %s node", path, strings.ReplaceAll(format, "%d", "N"))
	}
	return nil
}
