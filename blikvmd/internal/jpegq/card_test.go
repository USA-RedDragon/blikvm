package jpegq

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

type portWrite struct {
	addr uint16
	v    byte
}

type fakePort struct {
	writes []portWrite
	table  Tables
	index  byte
	failAt int
}

func (p *fakePort) WriteXDATA(addr uint16, v byte) error {
	if p.failAt > 0 && len(p.writes) == p.failAt {
		return errors.New("broken pipe")
	}
	p.writes = append(p.writes, portWrite{addr, v})
	switch addr {
	case portIndex:
		p.index = v
	case portData:
		p.table[p.index] = v
	}
	return nil
}

func TestWriteTablesUsesOnlyTheTablePort(t *testing.T) {
	var p fakePort
	want := ForQuality(85)
	if err := WriteTables(t.Context(), &p, want); err != nil {
		t.Fatal(err)
	}
	if p.table != want {
		t.Fatal("port content differs from the tables")
	}
	if len(p.writes) != 2*TableLen {
		t.Fatalf("%d writes, want %d", len(p.writes), 2*TableLen)
	}
	for i, w := range p.writes {
		if (i%2 == 0 && (w.addr != portIndex || int(w.v) != i/2)) || (i%2 == 1 && w.addr != portData) {
			t.Fatalf("write %d is %#x=%d", i, w.addr, w.v)
		}
	}
}

func TestWriteTablesStops(t *testing.T) {
	p := fakePort{failAt: 10}
	if err := WriteTables(t.Context(), &p, ForQuality(80)); err == nil {
		t.Fatal("no error from a failing port")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var q fakePort
	if err := WriteTables(ctx, &q, ForQuality(80)); !errors.Is(err, context.Canceled) || len(q.writes) != 0 {
		t.Fatalf("err %v after %d writes", err, len(q.writes))
	}
}

func TestHIDPortRefusesOtherAddresses(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "hidraw")
	if err != nil {
		t.Fatal(err)
	}
	p := &HIDPort{f: f}
	defer p.Close()
	for _, a := range []uint16{0xf800, 0xf01f, 0xf825, 0xf828, 0} {
		if err := p.WriteXDATA(a, 1); err == nil {
			t.Errorf("%#x accepted", a)
		}
	}
}

func TestFindHIDRaw(t *testing.T) {
	root := t.TempDir()
	mk := func(name, uevent string) {
		d := filepath.Join(root, "sys/class/hidraw", name, "device")
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "uevent"), []byte(uevent), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := FindHIDRaw(root); err == nil {
		t.Fatal("found a node in an empty tree")
	}
	mk("hidraw0", "DRIVER=hid-generic\nHID_ID=0003:0000046D:0000C52B\nHID_NAME=Keyboard\n")
	if _, err := FindHIDRaw(root); err == nil {
		t.Fatal("took a keyboard for the capture chip")
	}
	mk("hidraw1", "DRIVER=hid-generic\nHID_ID=0003:0000345F:00002131\nHID_NAME=MACROSILICON USB2 Video\n")
	got, err := FindHIDRaw(root)
	if err != nil || got != filepath.Join(root, "dev/hidraw1") {
		t.Fatalf("got %q, %v", got, err)
	}
}
