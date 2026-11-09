package screen

import (
	"encoding/binary"
	"image"
)

// ToRGB565 converts img to little endian RGB565 for a panel of the same
// size, rotating it clockwise by rotation degrees (0, 90, 180 or 270).
// stride is the framebuffer line length in bytes.
func ToRGB565(img *image.RGBA, rotation, stride int) []byte {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	pw, ph := w, h
	if rotation == 90 || rotation == 270 {
		pw, ph = h, w
	}
	if stride < pw*2 {
		stride = pw * 2
	}
	out := make([]byte, stride*ph)
	for y := 0; y < h; y++ {
		row := img.Pix[y*img.Stride:]
		for x := 0; x < w; x++ {
			p := row[x*4:]
			v := uint16(p[0]>>3)<<11 | uint16(p[1]>>2)<<5 | uint16(p[2]>>3)
			var dx, dy int
			switch rotation {
			case 90:
				dx, dy = h-1-y, x
			case 180:
				dx, dy = w-1-x, h-1-y
			case 270:
				dx, dy = y, w-1-x
			default:
				dx, dy = x, y
			}
			o := dy*stride + dx*2
			binary.LittleEndian.PutUint16(out[o:], v)
		}
	}
	return out
}
