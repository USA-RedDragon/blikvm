package web

import (
	"encoding/binary"
	"encoding/json"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// TestVideoWSLinkSentRate checks the sent rate in the link report while
// the browser's feedback messages come in pairs, as they do when its timer
// fires late twice in a row: the time between the two holds no frame. The
// report must still give the rate of the last second, near the rate the
// client received, not the bytes since the previous message.
func TestVideoWSLinkSentRate(t *testing.T) {
	v := newVideoEnv(t)
	c, ctx := v.dial(t, v.login(t))
	next(t, ctx, c)
	sendJSON(t, ctx, c, map[string]any{"t": "webcodecs", "preset": "high"})
	if m, _ := next(t, ctx, c); m["t"] != "started" {
		t.Fatalf("start: %v", m)
	}
	s := v.sub(t)

	type msg struct {
		at   time.Time
		typ  websocket.MessageType
		data []byte
	}
	msgs := make(chan msg, 1024)
	go func() {
		for {
			typ, data, err := c.Read(ctx)
			if err != nil {
				close(msgs)
				return
			}
			msgs <- msg{time.Now(), typ, data}
		}
	}()

	type got struct {
		at    time.Time
		bytes int
	}
	var recv []got
	var fb [][3]int64
	var hdr bool
	var checked, bad int
	start := time.Now()
	frame := time.NewTicker(time.Second / 30)
	defer frame.Stop()
	pair := time.NewTicker(300 * time.Millisecond)
	defer pair.Stop()
	for i := 0; time.Since(start) < 4*time.Second; {
		select {
		case <-frame.C:
			v.send(s, i%6)
			i++
		case <-pair.C:
			if len(fb) > 0 {
				sendJSON(t, ctx, c, map[string]any{"t": "fb", "f": fb[:len(fb)-1]})
				sendJSON(t, ctx, c, map[string]any{"t": "fb", "f": fb[len(fb)-1:]})
				fb = nil
			}
		case m, ok := <-msgs:
			if !ok {
				t.Fatal("socket closed")
			}
			if m.typ == websocket.MessageBinary {
				recv = append(recv, got{m.at, len(m.data)})
				us := m.at.UnixMicro()
				if !hdr && len(m.data) == VideoHeaderLen && m.data[0] == VideoFrameVersion {
					fb = append(fb, [3]int64{int64(binary.BigEndian.Uint32(m.data[4:])), us, us})
					hdr = true
				} else if hdr {
					if len(fb) > 0 {
						fb[len(fb)-1][2] = us
					}
					hdr = false
				}
				continue
			}
			var j map[string]any
			if json.Unmarshal(m.data, &j) != nil || j["t"] != "stats" || time.Since(start) < 2*time.Second {
				continue
			}
			l, ok := j["link"].(map[string]any)
			if !ok {
				continue
			}
			bytes := 0
			for _, r := range recv {
				if m.at.Sub(r.at) < time.Second {
					bytes += r.bytes
				}
			}
			want := float64(bytes * 8)
			sent, _ := l["sent_rate"].(float64)
			t.Logf("link sent %.0f bit/s, received in the last second %.0f bit/s", sent, want)
			checked++
			if sent < 0.6*want || sent > 1.6*want {
				bad++
			}
		}
	}
	if checked < 1 {
		t.Fatal("no link reports")
	}
	if bad > 0 {
		t.Errorf("%d of %d link reports are off the received rate by more than 40%%", bad, checked)
	}
}
