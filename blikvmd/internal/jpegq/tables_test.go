package jpegq

import (
	"bytes"
	"encoding/hex"
	"image"
	"image/jpeg"
	"strings"
	"testing"
)

// The DQT tables of a frame from the BliKVM v4's capture chip with its
// stock tables (zigzag order).
const stockLuma = "08 06 06 07 06 05 08 07 07 07 09 09 08 0a 0c 14 0d 0c 0b 0b 0c 19 12 13 0f 14 1d 1a 1f 1e 1d 1a " +
	"1c 1c 20 24 2e 27 20 22 2c 23 1c 1c 28 37 29 2c 30 31 34 34 34 1f 27 39 3d 38 32 3c 2e 33 34 32"

const stockChroma = "01 09 09 09 0c 0b 0c 18 0d 0d 18 32 21 1c 21 32 32 32 32 32 32 32 32 32 32 32 32 32 32 32 32 32 " +
	"32 32 32 32 32 32 32 32 32 32 32 32 32 32 32 32 32 32 32 32 32 32 32 32 32 32 32 32 32 32 32 32"

func unhex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(strings.ReplaceAll(s, " ", ""))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestStockTablesMatchTheChip(t *testing.T) {
	st := StockTables()
	if !bytes.Equal(st[:64], unhex(t, stockLuma)) {
		t.Errorf("luma\n got % x\nwant %s", st[:64], stockLuma)
	}
	if !bytes.Equal(st[64:], unhex(t, stockChroma)) {
		t.Errorf("chroma\n got % x\nwant %s", st[64:], stockChroma)
	}
	q75 := ForQuality(75)
	if !bytes.Equal(q75[:64], st[:64]) {
		t.Error("the stock luma table is not quality 75")
	}
	if TablesFor(Stock) != st {
		t.Error("TablesFor(Stock) is not the stock tables")
	}
}

func encode(t *testing.T, q int) []byte {
	t.Helper()
	img := image.NewYCbCr(image.Rect(0, 0, 64, 32), image.YCbCrSubsampleRatio422)
	for i := range img.Y {
		img.Y[i] = byte(i * 7)
	}
	var b bytes.Buffer
	if err := jpeg.Encode(&b, img, &jpeg.Options{Quality: q}); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// Go's encoder scales the same Annex K tables the same way as libjpeg, so
// its DQT segment must equal ForQuality.
func TestForQualityMatchesLibjpegScaling(t *testing.T) {
	for _, q := range []int{1, 10, 25, 50, 60, 75, 80, 90, 95, 100} {
		got, ok := DQT(encode(t, q))
		if !ok {
			t.Fatalf("q%d: no DQT", q)
		}
		if want := ForQuality(q); got != want {
			t.Errorf("q%d:\n got % x\nwant % x", q, got, want)
		}
		if e := Estimate(ForQuality(q)); e != q && q > 1 {
			t.Errorf("Estimate(q%d) = %d", q, e)
		}
	}
	for i, v := range ForQuality(100) {
		if v != 1 {
			t.Fatalf("q100 entry %d is %d", i, v)
		}
	}
}

func TestQualitiesAreFinerUpward(t *testing.T) {
	prev := ForQuality(Qualities[0])
	for _, q := range Qualities[1:] {
		cur := ForQuality(q)
		for i := range cur {
			if cur[i] > prev[i] {
				t.Fatalf("q%d entry %d is coarser than the step below", q, i)
			}
		}
		prev = cur
	}
	if Qualities[len(Qualities)-1] > MaxQuality || Qualities[0] < MinQuality {
		t.Fatal("a step is outside the helper's bounds")
	}
}

func TestDQTRejectsBadFrames(t *testing.T) {
	good := encode(t, 80)
	for name, b := range map[string][]byte{
		"empty":     nil,
		"not jpeg":  []byte("hello world"),
		"truncated": good[:30],
		"16-bit": func() []byte {
			b := bytes.Clone(good)
			i := bytes.Index(b, []byte{0xff, 0xdb})
			b[i+4] |= 0x10
			return b
		}(),
	} {
		if _, ok := DQT(b); ok {
			t.Errorf("%s: DQT reported ok", name)
		}
	}
	if _, ok := DQT(good); !ok {
		t.Fatal("good frame rejected")
	}
}
