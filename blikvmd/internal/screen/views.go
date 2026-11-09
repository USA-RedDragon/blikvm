package screen

import (
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"time"

	"golang.org/x/image/font"
	"rsc.io/qr"
)

//nolint:gochecknoglobals // color palette; color.RGBA values cannot be constants
var (
	colAccent = color.RGBA{0x3d, 0x8b, 0xfd, 0xff}
	colTrack  = color.RGBA{0x2a, 0x31, 0x40, 0xff}
	colDanger = color.RGBA{0xc9, 0x3c, 0x32, 0xff}
	colWhite  = color.RGBA{0xff, 0xff, 0xff, 0xff}
	colBlack  = color.RGBA{0, 0, 0, 0xff}
)

func fill(img *image.RGBA, r image.Rectangle, c color.RGBA) {
	draw.Draw(img, r, image.NewUniform(c), image.Point{}, draw.Src)
}

func centered(img *image.RGBA, face font.Face, c color.Color, y int, s string) {
	w := img.Bounds().Dx()
	s = fit(face, s, w-12)
	tw := font.MeasureString(face, s).Round()
	text(img, face, c, (w-tw)/2, y, s)
}

func canvas(w, h int, title string, head color.RGBA) *image.RGBA {
	faceOnce.Do(loadFaces)
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	fill(img, img.Bounds(), colBG)
	if title != "" {
		fill(img, image.Rect(0, 0, w, 36), head)
		centered(img, titleFace, colTitle, 26, title)
	}
	return img
}

func bar(img *image.RGBA, r image.Rectangle, frac float64, c color.RGBA) {
	fill(img, r, colTrack)
	frac = min(1, max(0, frac))
	fill(img, image.Rect(r.Min.X, r.Min.Y, r.Min.X+int(frac*float64(r.Dx())+0.5), r.Max.Y), c)
}

// SetupView is what the first-run setup page shows.
type SetupView struct {
	URL  string
	Code string
	// Left is the time until the code is replaced, out of Life.
	Left time.Duration
	Life time.Duration
}

// RenderSetup draws the first-run setup page.
func RenderSetup(v SetupView, w, h int) *image.RGBA {
	img := canvas(w, h, "Set up BliKVM", colHeader)
	centered(img, labelFace, colLabel, 62, "Open in a browser")
	url := v.URL
	if url == "" {
		url = "waiting for an address"
	}
	centered(img, rowFace, colValue, 86, url)
	centered(img, labelFace, colLabel, 122, "Setup code")
	centered(img, codeFace, colWhite, 176, v.Code)
	frac := 0.0
	if v.Life > 0 {
		frac = float64(v.Left) / float64(v.Life)
	}
	bar(img, image.Rect(30, 192, w-30, 198), frac, colAccent)
	secs := int((v.Left + time.Second - 1) / time.Second)
	centered(img, labelFace, colLabel, 224, fmt.Sprintf("New code in %d:%02d", secs/60, secs%60))
	return img
}

// RenderInfo draws the address view with a QR code for url.
func RenderInfo(ip, url string, w, h int) *image.RGBA {
	img := canvas(w, h, "", colHeader)
	if c, err := qr.Encode(url, qr.M); err == nil && url != "" {
		const quiet = 3
		side := 172
		scale := side / (c.Size + 2*quiet)
		total := scale * (c.Size + 2*quiet)
		x0, y0 := (w-total)/2, 8
		fill(img, image.Rect(x0, y0, x0+total, y0+total), colWhite)
		for y := 0; y < c.Size; y++ {
			for x := 0; x < c.Size; x++ {
				if c.Black(x, y) {
					px, py := x0+(x+quiet)*scale, y0+(y+quiet)*scale
					fill(img, image.Rect(px, py, px+scale, py+scale), colBlack)
				}
			}
		}
	}
	if ip == "" {
		ip = "no address"
	}
	centered(img, bigFace, colWhite, 212, ip)
	centered(img, labelFace, colLabel, 233, "Scan to open the web UI")
	return img
}

// RenderHold draws the "hold to reboot" view.
func RenderHold(progress float64, w, h int) *image.RGBA {
	img := canvas(w, h, "Hold to reboot", colWarn)
	centered(img, midFace, colValue, 84, "Keep holding")
	bar(img, image.Rect(20, 110, w-20, 138), progress, colWarn)
	centered(img, rowFace, colValue, 172, fmt.Sprintf("%d%%", int(progress*100)))
	centered(img, labelFace, colLabel, 214, "Release to cancel")
	return img
}

// RenderCountdown draws the reboot countdown.
func RenderCountdown(secs int, w, h int) *image.RGBA {
	img := canvas(w, h, "Reboot", colDanger)
	centered(img, midFace, colValue, 74, "Rebooting in")
	centered(img, hugeFace, colWhite, 166, fmt.Sprintf("%d", secs))
	centered(img, labelFace, colLabel, 214, "Press a button to cancel")
	return img
}

// RenderRebooting draws the final reboot message.
func RenderRebooting(dryRun bool, w, h int) *image.RGBA {
	img := canvas(w, h, "Reboot", colDanger)
	if dryRun {
		centered(img, bigFace, colWhite, 120, "Reboot skipped")
		centered(img, labelFace, colLabel, 150, "dry run: the reboot command is disabled")
		return img
	}
	centered(img, bigFace, colWhite, 130, "Rebooting...")
	return img
}
