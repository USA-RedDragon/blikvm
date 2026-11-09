//go:build linux

package gadget

import (
	"io"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/USA-RedDragon/blikvm/blikvmd/internal/hid"
)

func TestEndpointBurstKeepsMotion(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	e := &Endpoint{f: w, ch: make(chan []byte, 16), done: make(chan struct{}),
		log: slog.New(slog.NewTextHandler(io.Discard, nil)), deltas: hid.RelMouseDeltas, carry: make([]int, len(hid.RelMouseDeltas))}
	for range 40 {
		rep := hid.RelReport(0, 100, -50, 1, 0)
		_ = e.WriteReport(rep[:])
	}
	e.wg.Add(1)
	go e.writer()
	defer e.Close()
	var dx, dy, wheel int
	buf := make([]byte, hid.RelMouseReportLen)
	deadline := time.Now().Add(5 * time.Second)
	_ = r.SetReadDeadline(deadline)
	for dx < 4000 || dy > -2000 || wheel < 40 {
		if _, err := io.ReadFull(r, buf); err != nil {
			t.Fatalf("after dx %d dy %d wheel %d: %v", dx, dy, wheel, err)
		}
		dx += int(int8(buf[1]))
		dy += int(int8(buf[2]))
		wheel += int(int8(buf[3]))
	}
	if dx != 4000 || dy != -2000 || wheel != 40 {
		t.Fatalf("host got dx %d dy %d wheel %d, want 4000 -2000 40", dx, dy, wheel)
	}
}
