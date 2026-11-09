package stream

import (
	"errors"
	"io"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"
)

// slowCloseDev is a capture device that holds the device for a while
// after Close starts, like a V4L2 device that frees its buffers.
type slowCloseDev struct{ held *atomic.Bool }

func (d *slowCloseDev) Read(dst []byte, _ int) ([]byte, time.Time, error) {
	time.Sleep(5 * time.Millisecond)
	return append(dst, 0xff, 0xd8, 1, 2, 0xff, 0xd9), time.Now(), nil
}

func (d *slowCloseDev) Close() error {
	time.Sleep(30 * time.Millisecond)
	d.held.Store(false)
	return nil
}

func TestResubscribeDuringIdleStop(t *testing.T) {
	var held atomic.Bool
	var busy atomic.Int32
	open := func() (Capturer, error) {
		if !held.CompareAndSwap(false, true) {
			busy.Add(1)
			return nil, errors.New("device busy")
		}
		return &slowCloseDev{held: &held}, nil
	}
	b := NewBroker(open, 0, 50*time.Millisecond, slog.New(slog.NewTextHandler(io.Discard, nil)))
	s := b.Subscribe()
	<-s.C()
	s.Close()
	deadline := time.Now().Add(5 * time.Second)
	for b.Stats().Running {
		if time.Now().After(deadline) {
			t.Fatal("capture did not stop")
		}
		time.Sleep(100 * time.Microsecond)
	}
	s = b.Subscribe()
	defer s.Close()
	<-s.C()
	if n := busy.Load(); n > 0 {
		t.Fatalf("a new capture opened the device %d times while the old one still held it", n)
	}
}
