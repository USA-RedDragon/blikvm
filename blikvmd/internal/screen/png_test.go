package screen

import (
	"image"
	"image/png"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func scale2(src *image.RGBA) *image.RGBA {
	b := src.Bounds()
	dst := image.NewRGBA(image.Rect(0, 0, 2*b.Dx(), 2*b.Dy()))
	for y := 0; y < dst.Bounds().Dy(); y++ {
		for x := 0; x < dst.Bounds().Dx(); x++ {
			dst.SetRGBA(x, y, src.RGBAAt(x/2, y/2))
		}
	}
	return dst
}

func writePNG(t *testing.T, path string, img image.Image) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := png.Encode(f, img); err != nil {
		t.Fatal(err)
	}
}

func TestWriteRenders(t *testing.T) {
	dir := os.Getenv("BLIKVMD_RENDERS")
	if dir == "" {
		t.Skip("set BLIKVMD_RENDERS to a directory to write preview PNGs")
	}
	views := map[string]*image.RGBA{
		"setup":     RenderSetup(SetupView{URL: "https://192.0.2.10/", Code: "K7RWD", Left: 126 * time.Second, Life: 3 * time.Minute}, 240, 240),
		"status":    Render(sample(), 240, 240),
		"info":      RenderInfo("192.0.2.10", "https://192.0.2.10/", 240, 240),
		"hold":      RenderHold(0.4, 240, 240),
		"countdown": RenderCountdown(3, 240, 240),
		"rebooting": RenderRebooting(false, 240, 240),
	}
	for name, img := range views {
		writePNG(t, filepath.Join(dir, name+".png"), img)
		writePNG(t, filepath.Join(dir, name+"@2x.png"), scale2(img))
	}
}
