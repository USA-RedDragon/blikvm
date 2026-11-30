package web

import (
	"context"
	"crypto/tls"
	"net"
	"time"

	"golang.org/x/sys/unix"
)

// ackClock measures the link rate of a TCP connection that sends in
// bursts, such as an MJPEG stream, from the rate at which the peer's ACKs
// come back while a burst drains: after each frame it polls tcpi_bytes_acked
// every millisecond, from the first ACK of the burst to the last poll
// before the burst is fully acknowledged. While a burst drains the ACKs
// arrive at the rate of the narrowest link on the path. It counts the
// segments the peer has (tcpi_delivered, which includes SACKed ones), so
// that a retransmission that fills a hole does not count all the data
// behind it at once.
//
// The kernel's tcpi_delivery_rate does not fit: it keeps the highest
// sample until one that is not app-limited replaces it, and each frame of
// a stream starts app-limited, so it never falls. tcpi_busy_time counts
// the round trip of each burst as busy, so bytes over busy time comes out
// far below the link rate.
type ackClock struct {
	c     *net.TCPConn
	kick  chan struct{}
	every time.Duration
	// minBytes is the least data a sample must span.
	minBytes uint64
}

func newAckClock(c net.Conn) *ackClock {
	if tc, isTLS := c.(*tls.Conn); isTLS {
		c = tc.NetConn()
	}
	tcp, isTCP := c.(*net.TCPConn)
	if !isTCP {
		return nil
	}
	if _, ok := tcpInfo(tcp); !ok {
		return nil
	}
	return &ackClock{c: tcp, kick: make(chan struct{}, 1), every: time.Millisecond, minBytes: 12 << 10}
}

// delivered returns the bytes the peer has received, by segments.
func delivered(info *unix.TCPInfo) uint64 {
	return uint64(info.Delivered) * uint64(info.Snd_mss)
}

func tcpInfo(c *net.TCPConn) (*unix.TCPInfo, bool) {
	rc, err := c.SyscallConn()
	if err != nil {
		return nil, false
	}
	var info *unix.TCPInfo
	var ierr error
	if err := rc.Control(func(fd uintptr) {
		info, ierr = unix.GetsockoptTCPInfo(int(fd), unix.IPPROTO_TCP, unix.TCP_INFO)
	}); err != nil || ierr != nil {
		return nil, false
	}
	return info, true
}

// sent tells the clock that a burst was handed to the socket.
func (a *ackClock) sent() {
	select {
	case a.kick <- struct{}{}:
	default:
	}
}

// run measures each burst until ctx ends and passes each rate in bit/s
// to sample. On a link that never drains it samples every maxSpan. A
// burst that is acknowledged too fast to time gives a lower bound: its
// size over the time from the send to the last ACK.
func (a *ackClock) run(ctx context.Context, sample func(bps float64, lowerBound bool)) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-a.kick:
		}
		for {
			bps, ok, lower, more := a.drain(ctx)
			if ok {
				sample(bps, lower)
			}
			if !more || ctx.Err() != nil {
				break
			}
		}
	}
}

// maxSpan is the longest time one sample spans.
const maxSpan = 250 * time.Millisecond

// drain polls until the data in flight is acknowledged, or for maxSpan,
// and returns the ACK rate in between, whether it is only a lower bound,
// and whether data is still in flight.
func (a *ackClock) drain(ctx context.Context) (bps float64, ok, lower, more bool) {
	info, ok := tcpInfo(a.c)
	if !ok {
		return 0, false, false, false
	}
	base := delivered(info)
	var firstT, lastT time.Time
	var first, last uint64
	t := time.NewTicker(a.every)
	defer t.Stop()
	start := time.Now()
	for {
		select {
		case <-ctx.Done():
			return 0, false, false, false
		case <-t.C:
		}
		now := time.Now()
		info, ok = tcpInfo(a.c)
		if !ok {
			return 0, false, false, false
		}
		if info.Unacked == 0 && info.Notsent_bytes == 0 {
			if all := delivered(info) - base; lastT.IsZero() && all >= a.minBytes {
				return float64(all) * 8 / now.Sub(start).Seconds(), true, true, false
			}
			break
		}
		if d := delivered(info); d != base && firstT.IsZero() {
			firstT, first = now, d
		} else if !firstT.IsZero() {
			lastT, last = now, d
		}
		if now.Sub(start) >= maxSpan {
			more = true
			break
		}
	}
	if lastT.IsZero() || last-first < a.minBytes || !lastT.After(firstT) {
		return 0, false, false, more
	}
	return float64(last-first) * 8 / lastT.Sub(firstT).Seconds(), true, false, more
}
