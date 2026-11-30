package hid

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

type reportSizes struct{ in, out int }

func parseDescriptor(t *testing.T, d []byte) reportSizes {
	t.Helper()
	var size, count int
	var bits reportSizes
	depth := 0
	for i := 0; i < len(d); {
		pfx := d[i]
		n := int(pfx & 3)
		if n == 3 {
			n = 4
		}
		if i+1+n > len(d) {
			t.Fatalf("item at %d runs past the end", i)
		}
		var v int
		for j := 0; j < n; j++ {
			v |= int(d[i+1+j]) << (8 * j)
		}
		switch pfx & 0xfc {
		case 0x74:
			size = v
		case 0x94:
			count = v
		case 0x80:
			bits.in += size * count
		case 0x90:
			bits.out += size * count
		case 0xa0:
			depth++
		case 0xc0:
			depth--
		}
		i += 1 + n
	}
	if depth != 0 {
		t.Fatalf("unbalanced collections: %d", depth)
	}
	return reportSizes{bits.in / 8, bits.out / 8}
}

func TestDescriptorSizes(t *testing.T) {
	cases := []struct {
		name    string
		d       []byte
		in, out int
	}{
		{"keyboard", KeyboardDescriptor, KeyboardReportLen, 1},
		{"abs", AbsMouseDescriptor, AbsMouseReportLen, 0},
		{"rel", RelMouseDescriptor, RelMouseReportLen, 0},
	}
	for _, c := range cases {
		got := parseDescriptor(t, c.d)
		if got.in != c.in || got.out != c.out {
			t.Errorf("%s: in %d out %d, want %d %d", c.name, got.in, got.out, c.in, c.out)
		}
	}
}

func TestKeyMapping(t *testing.T) {
	cases := map[string]byte{
		"KeyA": 0x04, "KeyZ": 0x1d, "Digit1": 0x1e, "Digit0": 0x27, "Enter": 0x28,
		"Escape": 0x29, "Space": 0x2c, "F1": 0x3a, "F12": 0x45, "ArrowUp": 0x52,
		"Delete": 0x4c, "NumpadEnter": 0x58, "ControlLeft": 0xe0, "MetaRight": 0xe7,
		"IntlBackslash": 0x64, "Backquote": 0x35,
	}
	for code, want := range cases {
		if got, ok := Usage(code); !ok || got != want {
			t.Errorf("Usage(%q) = %#x %v, want %#x", code, got, ok, want)
		}
	}
	if _, ok := Usage("Unidentified"); ok {
		t.Error("unknown code mapped")
	}
}

func TestKeyboardReport(t *testing.T) {
	var k Keyboard
	k.Press(0xe1)
	k.Press(0x04)
	k.Press(0x05)
	if r := k.Report(); r != [8]byte{0x02, 0, 0x04, 0x05, 0, 0, 0, 0} {
		t.Fatalf("report %x", r)
	}
	if k.Press(0x04) {
		t.Fatal("repeat press changed state")
	}
	k.Release(0x04)
	if r := k.Report(); r != [8]byte{0x02, 0, 0x05, 0, 0, 0, 0, 0} {
		t.Fatalf("after release %x", r)
	}
	for u := byte(0x10); u < 0x17; u++ {
		k.Press(u)
	}
	if r := k.Report(); r != [8]byte{0x02, 0, 1, 1, 1, 1, 1, 1} {
		t.Fatalf("rollover %x", r)
	}
	if !k.Reset() || k.Report() != [8]byte{} {
		t.Fatal("reset")
	}
	if k.Release(0xe0) {
		t.Fatal("release of idle modifier changed state")
	}
}

func TestMouseReports(t *testing.T) {
	r := AbsReport(0x05, 0x1234, 40000, -3, 200)
	want := [7]byte{0x05, 0x34, 0x12, 0xff, 0x7f, 0xfd, 0x7f}
	if r != want {
		t.Fatalf("abs %x, want %x", r, want)
	}
	if r := AbsReport(0, -5, 0, -500, 0); r[1] != 0 || r[2] != 0 || int8(r[5]) != -127 {
		t.Fatalf("abs clamp %x", r)
	}
	if r := RelReport(1, -1, 300, 1, 0); r != [5]byte{1, 0xff, 0x7f, 1, 0} {
		t.Fatalf("rel %x", r)
	}
}

type rec struct {
	mu sync.Mutex
	r  [][]byte
}

func (w *rec) WriteReport(b []byte) error {
	w.mu.Lock()
	w.r = append(w.r, append([]byte(nil), b...))
	w.mu.Unlock()
	return nil
}

func TestControllerKeys(t *testing.T) {
	kb, abs := &rec{}, &rec{}
	c := NewController(kb, abs, nil, 0)
	must(t, c.Key("ShiftLeft", true))
	must(t, c.Key("KeyA", true))
	must(t, c.Key("KeyA", true))
	must(t, c.Key("KeyA", false))
	must(t, c.Key("Nonsense", true))
	must(t, c.Key("ShiftLeft", false))
	want := [][]byte{{2, 0, 0, 0, 0, 0, 0, 0}, {2, 0, 4, 0, 0, 0, 0, 0}, {2, 0, 0, 0, 0, 0, 0, 0}, {0, 0, 0, 0, 0, 0, 0, 0}}
	if len(kb.r) != len(want) {
		t.Fatalf("%d reports: %x", len(kb.r), kb.r)
	}
	for i := range want {
		if !bytes.Equal(kb.r[i], want[i]) {
			t.Fatalf("report %d = %x, want %x", i, kb.r[i], want[i])
		}
	}
}

func TestControllerMouse(t *testing.T) {
	kb, abs, rel := &rec{}, &rec{}, &rec{}
	c := NewController(kb, abs, rel, 0)
	must(t, c.AbsMove(100, 200))
	must(t, c.AbsButtons(1))
	must(t, c.AbsButtons(1))
	must(t, c.Wheel(1, 0))
	must(t, c.ReleaseAll())
	if len(abs.r) != 4 {
		t.Fatalf("abs reports %x", abs.r)
	}
	if abs.r[1][0] != 1 || abs.r[1][1] != 100 || abs.r[2][5] != 1 || abs.r[3][0] != 0 || abs.r[3][1] != 100 {
		t.Fatalf("abs reports %x", abs.r)
	}
	must(t, c.RelMove(300, 0, 0))
	if len(rel.r) != 3 || int8(rel.r[0][1]) != 127 || int8(rel.r[2][1]) != 46 {
		t.Fatalf("rel split %x", rel.r)
	}
}

func TestPaste(t *testing.T) {
	kb := &rec{}
	c := NewController(kb, &rec{}, nil, 0)
	must(t, c.Key("ControlLeft", true))
	kb.r = nil
	us, _ := LayoutByID("us")
	skipped, err := c.Paste(context.Background(), "aB\r\né", us)
	if err != nil {
		t.Fatal(err)
	}
	if skipped != 1 {
		t.Fatalf("skipped %d", skipped)
	}
	want := [][]byte{
		{0, 0, 0, 0, 0, 0, 0, 0},
		{0, 0, 4, 0, 0, 0, 0, 0}, {0, 0, 0, 0, 0, 0, 0, 0},
		{2, 0, 0, 0, 0, 0, 0, 0}, {2, 0, 5, 0, 0, 0, 0, 0}, {0, 0, 0, 0, 0, 0, 0, 0},
		{0, 0, 0x28, 0, 0, 0, 0, 0}, {0, 0, 0, 0, 0, 0, 0, 0},
	}
	checkReports(t, kb.r, want)
}

func TestPasteLayoutAltGrAndDeadKey(t *testing.T) {
	kb := &rec{}
	c := NewController(kb, &rec{}, nil, 0)
	de, _ := LayoutByID("de")
	if _, err := c.Paste(context.Background(), "@é", de); err != nil {
		t.Fatal(err)
	}
	want := [][]byte{
		{0x40, 0, 0, 0, 0, 0, 0, 0}, {0x40, 0, 0x14, 0, 0, 0, 0, 0}, {0, 0, 0, 0, 0, 0, 0, 0},
		{0, 0, 0x2e, 0, 0, 0, 0, 0}, {0, 0, 0, 0, 0, 0, 0, 0},
		{0, 0, 0x08, 0, 0, 0, 0, 0}, {0, 0, 0, 0, 0, 0, 0, 0},
	}
	checkReports(t, kb.r, want)
}

func TestTypeKeepsHeldKeys(t *testing.T) {
	kb := &rec{}
	c := NewController(kb, &rec{}, nil, 0)
	us, _ := LayoutByID("us")
	must(t, c.Key("ControlLeft", true))
	must(t, c.Type(context.Background(), "cA", us))
	must(t, c.Key("ControlLeft", false))
	want := [][]byte{
		{1, 0, 0, 0, 0, 0, 0, 0},
		{1, 0, 6, 0, 0, 0, 0, 0}, {1, 0, 0, 0, 0, 0, 0, 0},
		{3, 0, 0, 0, 0, 0, 0, 0}, {3, 0, 4, 0, 0, 0, 0, 0}, {1, 0, 0, 0, 0, 0, 0, 0},
		{0, 0, 0, 0, 0, 0, 0, 0},
	}
	checkReports(t, kb.r, want)
}

func TestTypeLayoutAndLimits(t *testing.T) {
	kb := &rec{}
	c := NewController(kb, &rec{}, nil, 0)
	de, _ := LayoutByID("de")
	must(t, c.Type(context.Background(), "z\u2603@", de))
	want := [][]byte{
		{0, 0, 0x1c, 0, 0, 0, 0, 0}, {0, 0, 0, 0, 0, 0, 0, 0},
		{0x40, 0, 0, 0, 0, 0, 0, 0}, {0x40, 0, 0x14, 0, 0, 0, 0, 0}, {0, 0, 0, 0, 0, 0, 0, 0},
	}
	checkReports(t, kb.r, want)
	if err := c.Type(context.Background(), strings.Repeat("a", MaxType+1), de); err == nil {
		t.Fatal("too long text typed")
	}
	c.pasting = true
	if err := c.Type(context.Background(), "a", de); !errors.Is(err, ErrPasteBusy) {
		t.Fatalf("type during paste: %v", err)
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func checkReports(t *testing.T, got, want [][]byte) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%d reports: %x", len(got), got)
	}
	for i := range want {
		if !bytes.Equal(got[i], want[i]) {
			t.Fatalf("report %d = %x, want %x", i, got[i], want[i])
		}
	}
}

type wakeCount struct{ n int }

func (w *wakeCount) Wake() { w.n++ }

func TestWakeAndResync(t *testing.T) {
	kb, abs := &rec{}, &rec{}
	c := NewController(kb, abs, nil, 0)
	w := &wakeCount{}
	c.SetWaker(w)
	must(t, c.AbsMove(10, 20))
	must(t, c.Key("KeyA", false))
	if w.n != 0 {
		t.Fatalf("motion or key release woke the host: %d", w.n)
	}
	must(t, c.Key("KeyA", true))
	must(t, c.AbsButtons(1))
	must(t, c.AbsButtons(0))
	must(t, c.Wheel(1, 0))
	if w.n != 3 {
		t.Fatalf("%d wakeups, want 3", w.n)
	}
	kb.r, abs.r = nil, nil
	if err := c.Resync(); err != nil {
		t.Fatal(err)
	}
	checkReports(t, kb.r, [][]byte{{0, 0, 4, 0, 0, 0, 0, 0}})
	checkReports(t, abs.r, [][]byte{{0, 10, 0, 20, 0, 0, 0}})
}

func TestPasteBusyAndCancel(t *testing.T) {
	c := NewController(&rec{}, &rec{}, nil, 20*time.Millisecond)
	us, _ := LayoutByID("us")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := c.Paste(ctx, "hello world", us)
		done <- err
	}()
	time.Sleep(30 * time.Millisecond)
	if _, err := c.Paste(context.Background(), "x", us); !errors.Is(err, ErrPasteBusy) {
		t.Fatalf("second paste: %v", err)
	}
	cancel()
	if err := <-done; err == nil {
		t.Fatal("cancel ignored")
	}
	if _, err := c.Paste(context.Background(), string(make([]byte, MaxPaste+1)), us); err == nil {
		t.Fatal("oversize paste accepted")
	}
}

func TestLEDs(t *testing.T) {
	c := NewController(&rec{}, &rec{}, nil, 0)
	ch, cancel := c.SubscribeLEDs()
	defer cancel()
	c.SetLEDs(ParseLEDs(LEDCapsLock | LEDNumLock))
	got := <-ch
	if !got.Caps || !got.Num || got.Scroll {
		t.Fatalf("%+v", got)
	}
	c.SetLEDs(got)
	select {
	case <-ch:
		t.Fatal("notified without change")
	default:
	}
}

type countW struct{ n int }

func (c *countW) WriteReport([]byte) error { c.n++; return nil }

func TestRelMoveHugeIsBounded(t *testing.T) {
	rel := &countW{}
	c := NewController(&countW{}, &countW{}, rel, 0)
	done := make(chan error, 1)
	go func() { done <- c.RelMove(1<<62, -1<<62, 0) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("a huge relative move holds the controller")
	}
	if want := (MaxRelMove + 126) / 127; rel.n > want {
		t.Fatalf("%d reports for one move, want at most %d", rel.n, want)
	}
}

// lossyW drops every report after the first keep, like an endpoint whose
// host is asleep.
type lossyW struct {
	keep, n int
	drops   uint64
}

func (w *lossyW) WriteReport([]byte) error {
	w.n++
	if w.n > w.keep {
		w.drops++
	}
	return nil
}

func (w *lossyW) Drops() uint64 { return w.drops }

func TestPasteReportsLostKeystrokes(t *testing.T) {
	us, _ := LayoutByID("us")
	c := NewController(&lossyW{keep: 4}, &countW{}, nil, 0)
	if _, err := c.Paste(context.Background(), "hello world", us); !errors.Is(err, ErrPasteLost) {
		t.Fatalf("paste with lost reports: %v, want ErrPasteLost", err)
	}
	c = NewController(&lossyW{keep: 1 << 20}, &countW{}, nil, 0)
	if _, err := c.Paste(context.Background(), "hello world", us); err != nil {
		t.Fatal(err)
	}
}
