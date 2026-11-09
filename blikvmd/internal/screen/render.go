// Package screen draws a status page on the front ST7789 panel.
package screen

import (
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"sync"

	"golang.org/x/image/font"
	"golang.org/x/image/font/gofont/gobold"
	"golang.org/x/image/font/gofont/gomonobold"
	"golang.org/x/image/font/gofont/goregular"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/math/fixed"
)

// Status is what the page shows.
type Status struct {
	Title      string
	Hostname   string
	IP         string
	TempC      float64
	HasTemp    bool
	Uptime     string
	Load1      float64
	MemUsedPct int
	Viewers    int
	USB        string
	ATX        bool
	PowerLED   bool
}

//nolint:gochecknoglobals // color palette; color.RGBA values cannot be constants
var (
	colBG     = color.RGBA{0x10, 0x14, 0x1c, 0xff}
	colHeader = color.RGBA{0x1d, 0x4e, 0x89, 0xff}
	colTitle  = color.RGBA{0xff, 0xff, 0xff, 0xff}
	colLabel  = color.RGBA{0x8b, 0x95, 0xa5, 0xff}
	colValue  = color.RGBA{0xe8, 0xec, 0xf2, 0xff}
	colOn     = color.RGBA{0x3f, 0xb9, 0x50, 0xff}
	colOff    = color.RGBA{0x5a, 0x62, 0x6e, 0xff}
	colWarn   = color.RGBA{0xf0, 0x88, 0x3e, 0xff}
)

//nolint:gochecknoglobals // font faces parsed once on the first render and shared by every view
var (
	faceOnce           sync.Once
	titleFace, rowFace font.Face
	labelFace          font.Face
	codeFace, hugeFace font.Face
	bigFace, midFace   font.Face
)

func loadFaces() {
	reg, err := opentype.Parse(goregular.TTF)
	if err != nil {
		panic(err)
	}
	bold, err := opentype.Parse(gobold.TTF)
	if err != nil {
		panic(err)
	}
	mk := func(f *opentype.Font, size float64) font.Face {
		face, err := opentype.NewFace(f, &opentype.FaceOptions{Size: size, DPI: 72, Hinting: font.HintingFull})
		if err != nil {
			panic(err)
		}
		return face
	}
	mono, err := opentype.Parse(gomonobold.TTF)
	if err != nil {
		panic(err)
	}
	titleFace = mk(bold, 21)
	rowFace = mk(bold, 17)
	labelFace = mk(reg, 15)
	codeFace = mk(mono, 48)
	hugeFace = mk(bold, 80)
	bigFace = mk(bold, 28)
	midFace = mk(bold, 20)
}

func text(dst draw.Image, face font.Face, c color.Color, x, y int, s string) {
	d := &font.Drawer{Dst: dst, Src: image.NewUniform(c), Face: face, Dot: fixed.P(x, y)}
	d.DrawString(s)
}

func fit(face font.Face, s string, maxWidth int) string {
	if font.MeasureString(face, s).Round() <= maxWidth {
		return s
	}
	r := []rune(s)
	for len(r) > 0 {
		r = r[:len(r)-1]
		t := string(r) + "…"
		if font.MeasureString(face, t).Round() <= maxWidth {
			return t
		}
	}
	return ""
}

// Render draws the status page in logical (unrotated) orientation.
func Render(st Status, w, h int) *image.RGBA {
	faceOnce.Do(loadFaces)
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.Draw(img, img.Bounds(), image.NewUniform(colBG), image.Point{}, draw.Src)
	draw.Draw(img, image.Rect(0, 0, w, 36), image.NewUniform(colHeader), image.Point{}, draw.Src)
	title := st.Title
	if title == "" {
		title = "BliKVM"
	}
	tw := font.MeasureString(titleFace, title).Round()
	text(img, titleFace, colTitle, (w-tw)/2, 26, title)

	type row struct {
		label, value string
		dot          *color.RGBA
		valueColor   color.RGBA
	}
	temp := "n/a"
	tempColor := colValue
	if st.HasTemp {
		temp = fmt.Sprintf("%.1f °C", st.TempC)
		if st.TempC >= 75 {
			tempColor = colWarn
		}
	}
	ip := st.IP
	if ip == "" {
		ip = "no address"
	}
	rows := []row{
		{label: "Host", value: st.Hostname, valueColor: colValue},
		{label: "IP", value: ip, valueColor: colValue},
		{label: "CPU", value: temp, valueColor: tempColor},
		{label: "Uptime", value: st.Uptime, valueColor: colValue},
		{label: "Load", value: fmt.Sprintf("%.2f  mem %d%%", st.Load1, st.MemUsedPct), valueColor: colValue},
		{label: "Viewers", value: fmt.Sprintf("%d", st.Viewers), valueColor: colValue},
		{label: "USB", value: st.USB, valueColor: colValue},
	}
	if st.ATX {
		dot := colOff
		v := "off"
		if st.PowerLED {
			dot, v = colOn, "on"
		}
		rows = append(rows, row{label: "Power", value: v, dot: &dot, valueColor: colValue})
	}
	const left, valX, top, step = 10, 82, 62, 24
	for i, r := range rows {
		y := top + i*step
		text(img, labelFace, colLabel, left, y, r.label)
		x := valX
		if r.dot != nil {
			draw.Draw(img, image.Rect(x, y-12, x+12, y), image.NewUniform(*r.dot), image.Point{}, draw.Src)
			x += 18
		}
		text(img, rowFace, r.valueColor, x, y, fit(rowFace, r.value, w-x-6))
	}
	return img
}
