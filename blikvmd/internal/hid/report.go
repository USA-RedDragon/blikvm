package hid

import (
	"encoding/binary"
	"encoding/hex"
)

func mustHex(s string) []byte {
	b, err := hex.DecodeString(s)
	if err != nil {
		panic(err)
	}
	return b
}

//nolint:gochecknoglobals // report descriptors decoded once at init
var (
	// KeyboardDescriptor is a boot keyboard with 8 modifiers, 6 keys and 5 LEDs.
	KeyboardDescriptor = mustHex("05010906a101" +
		"050719e029e715002501750195088102" +
		"950175088103" +
		"95057501050819012905910295017503" + "9103" +
		"95067508150026ff00050719002aff008100" +
		"c0")

	// AbsMouseDescriptor is an absolute pointer with 8 buttons, 16-bit X/Y in
	// 0..32767, a vertical wheel and horizontal pan.
	AbsMouseDescriptor = mustHex("05010902a1010901a100" +
		"05091901290815002501950875018102" +
		"05010930093116000026ff7f751095028102" +
		"09381581257f750895018106" +
		"050c0a38021581257f750895018106" +
		"c0c0")

	// RelMouseDescriptor is a relative mouse with 8 buttons, int8 X/Y, wheel and pan.
	RelMouseDescriptor = mustHex("05010902a1010901a100" +
		"05091901290815002501950875018102" +
		"0501093009310938" + "1581257f750895038106" +
		"050c0a38021581257f750895018106" +
		"c0c0")
)

// Report lengths in bytes.
const (
	KeyboardReportLen = 8
	AbsMouseReportLen = 7
	RelMouseReportLen = 5
)

// Byte offsets of the signed relative fields (motion, wheel and pan) of
// the mouse reports. These fields carry changes, not state.
//
//nolint:gochecknoglobals // fixed offsets of the report layouts above
var (
	AbsMouseDeltas = []int{5, 6}
	RelMouseDeltas = []int{1, 2, 3, 4}
)

// LED bits in the keyboard output report.
const (
	LEDNumLock    = 0x01
	LEDCapsLock   = 0x02
	LEDScrollLock = 0x04
	LEDCompose    = 0x08
	LEDKana       = 0x10
)

// Keyboard tracks pressed keys and builds boot keyboard reports.
type Keyboard struct {
	mods byte
	keys []byte
}

// Press marks usage down. It reports whether the state changed.
func (k *Keyboard) Press(usage byte) bool {
	if b := modifierBit(usage); b != 0 {
		if k.mods&b != 0 {
			return false
		}
		k.mods |= b
		return true
	}
	for _, u := range k.keys {
		if u == usage {
			return false
		}
	}
	k.keys = append(k.keys, usage)
	return true
}

// Release marks usage up. It reports whether the state changed.
func (k *Keyboard) Release(usage byte) bool {
	if b := modifierBit(usage); b != 0 {
		if k.mods&b == 0 {
			return false
		}
		k.mods &^= b
		return true
	}
	for i, u := range k.keys {
		if u == usage {
			k.keys = append(k.keys[:i], k.keys[i+1:]...)
			return true
		}
	}
	return false
}

// Reset releases everything. It reports whether anything was down.
func (k *Keyboard) Reset() bool {
	changed := k.mods != 0 || len(k.keys) > 0
	k.mods = 0
	k.keys = k.keys[:0]
	return changed
}

// Report returns the 8-byte input report. More than six keys produce the
// ErrorRollOver report defined by the HID usage tables.
func (k *Keyboard) Report() [KeyboardReportLen]byte {
	var r [KeyboardReportLen]byte
	r[0] = k.mods
	if len(k.keys) > 6 {
		for i := 2; i < 8; i++ {
			r[i] = 0x01
		}
		return r
	}
	copy(r[2:], k.keys)
	return r
}

// AbsMax is the largest absolute coordinate.
const AbsMax = 32767

func clampI8(v int) int8 {
	if v > 127 {
		return 127
	}
	if v < -127 {
		return -127
	}
	return int8(v)
}

// deltaByte clamps v to a signed 8-bit field and encodes it in two's
// complement.
func deltaByte(v int) byte {
	return byte(clampI8(v)) //nolint:gosec // two's complement encoding of a signed HID field
}

func clampAbs(v int) uint16 {
	if v < 0 {
		return 0
	}
	if v > AbsMax {
		return AbsMax
	}
	return uint16(v)
}

// AbsReport encodes an absolute mouse report.
func AbsReport(buttons byte, x, y, wheel, pan int) [AbsMouseReportLen]byte {
	var r [AbsMouseReportLen]byte
	r[0] = buttons
	binary.LittleEndian.PutUint16(r[1:], clampAbs(x))
	binary.LittleEndian.PutUint16(r[3:], clampAbs(y))
	r[5] = deltaByte(wheel)
	r[6] = deltaByte(pan)
	return r
}

// RelReport encodes a relative mouse report.
func RelReport(buttons byte, dx, dy, wheel, pan int) [RelMouseReportLen]byte {
	return [RelMouseReportLen]byte{buttons, deltaByte(dx), deltaByte(dy), deltaByte(wheel), deltaByte(pan)}
}
