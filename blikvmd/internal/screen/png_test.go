package screen

import (
	"image/png"
	"os"
	"testing"
)

func TestWritePNG(t *testing.T) {
	out := os.Getenv("BLIKVMD_SCREEN_PNG")
	if out == "" {
		t.Skip("set BLIKVMD_SCREEN_PNG to write a preview")
	}
	f, err := os.Create(out)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := png.Encode(f, Render(sample(), 240, 240)); err != nil {
		t.Fatal(err)
	}
}
