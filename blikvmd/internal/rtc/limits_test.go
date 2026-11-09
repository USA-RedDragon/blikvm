package rtc

import (
	"context"
	"runtime"
	"testing"
	"time"
	"unsafe"

	"github.com/USA-RedDragon/blikvm/blikvmd/internal/h264"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/h264enc"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/ve"
)

func limitHub() *h264enc.Hub {
	src := &source{subs: make(chan *sub, 4)}
	return h264enc.NewHub(src.open, func() (ve.Engine, error) { return ve.NewSoft(), nil },
		h264enc.Options{Entropy: h264.CABAC, Queue: 64, MaxViewers: 4}, quiet)
}

func answer(t *testing.T, srv *Server, hub *h264enc.Hub) (*Session, error) {
	t.Helper()
	c := newClient(t, "4d001f")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	s, _, err := srv.Answer(ctx, c.offer(t), Hubs{Main: hub}, Rates{})
	c.pc.Close()
	return s, err
}

func TestOffersThatNeverConnectAreCheap(t *testing.T) {
	if unsafe.Sizeof(twccSent{}) > 16 {
		t.Fatalf("a TWCC entry takes %d bytes", unsafe.Sizeof(twccSent{}))
	}
	hub := limitHub()
	srv, err := New(Config{Loopback: true, Log: quiet})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	var ms runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&ms)
	before := ms.HeapAlloc
	var ss []*Session
	for range 10 {
		s, err := answer(t, srv, hub)
		if err != nil {
			t.Fatal(err)
		}
		ss = append(ss, s)
	}
	runtime.GC()
	runtime.ReadMemStats(&ms)
	grew := int64(ms.HeapAlloc) - int64(before)
	for _, s := range ss {
		s.Close()
	}
	if grew > 12<<20 {
		t.Fatalf("10 offers that never connected hold %.1f MB", float64(grew)/(1<<20))
	}
}
