package gadget

import (
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSerial(t *testing.T) {
	a := SerialFromSeed([]byte{1, 2, 3, 4, 5, 6, 7, 8})
	if len(a) != 16 || a != SerialFromSeed([]byte{1, 2, 3, 4, 5, 6, 7, 8}) {
		t.Fatalf("serial %q not stable", a)
	}
	if a == SerialFromSeed([]byte{1, 2, 3, 4, 5, 6, 7, 9}) {
		t.Fatal("different seeds gave the same serial")
	}
}

func TestEndpointBudget(t *testing.T) {
	g := &Gadget{opts: Options{RelativeMouse: true, MassStorage: true}}
	in := 0
	for _, f := range g.functions() {
		in++
		if f.name == "hid.keyboard" || f.name == "hid.mouse" || f.name == "hid.mouse_rel" {
			found := false
			for _, a := range f.attrs {
				if a == [2]string{"no_out_endpoint", "1"} {
					found = true
				}
			}
			if !found {
				t.Errorf("%s uses an OUT endpoint", f.name)
			}
		}
	}
	if in > 4 {
		t.Fatalf("%d IN endpoints, the musb UDC has 4", in)
	}
}

func TestAttachNeedsBoundGadget(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "g"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "g", "UDC"), []byte("\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := Attach(Options{Root: root, Name: "g"}, slog.New(slog.DiscardHandler))
	if err == nil || !strings.Contains(err.Error(), "gadget-up") {
		t.Fatalf("Attach on an unbound gadget: %v", err)
	}
}
