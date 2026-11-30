package web

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/USA-RedDragon/blikvm/blikvmd/internal/clock"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/hid"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/session"
	"github.com/coder/websocket"
)

type wsIn struct {
	T    string `json:"t"`
	Code string `json:"c"`
	Down bool   `json:"d"`
	X    int    `json:"x"`
	Y    int    `json:"y"`
	DX   int    `json:"dx"`
	DY   int    `json:"dy"`
	B    byte   `json:"b"`
	ID   uint32 `json:"id"`
	// S and Layout are the text and the target layout of a "text"
	// message, the text a phone keyboard inserted.
	S      string `json:"s"`
	Layout string `json:"layout"`
}

func (s *Server) handleWS(w http.ResponseWriter, r *http.Request) {
	sess := sessionFrom(r)
	c, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer func() { _ = c.CloseNow() }()
	c.SetReadLimit(4096)
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	s.d.Log.Info("websocket connected", "ip", clientIP(r), "user", sess.User)
	defer s.d.Log.Info("websocket closed", "ip", clientIP(r))

	send := func(ctx context.Context, v any) error {
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		wctx, wcancel := context.WithTimeout(ctx, 5*time.Second)
		defer wcancel()
		return c.Write(wctx, websocket.MessageText, b)
	}

	go func() {
		defer cancel()
		s.wsPush(ctx, c, send, r, sess)
	}()

	defer func() {
		if h := s.parts().HID; h != nil {
			_ = h.ReleaseAll()
		}
	}()
	for {
		_, data, err := c.Read(ctx)
		if err != nil {
			return
		}
		if !s.sessionStillValid(ctx, r, sess) {
			_ = c.Close(websocket.StatusPolicyViolation, "session expired")
			return
		}
		var m wsIn
		if json.Unmarshal(data, &m) != nil {
			continue
		}
		if m.T == msgPing {
			if send(ctx, map[string]any{"t": msgPong, "id": m.ID, keyServerUS: clock.NowMicros()}) != nil {
				return
			}
			continue
		}
		if h := s.parts().HID; h != nil && m.T == "text" {
			if l, ok := s.pasteLayout(m.Layout); ok {
				_ = h.Type(ctx, m.S, l)
			}
		} else if h != nil {
			wsHID(h, m)
		}
	}
}

// wsPush sends the status every second and LED changes, pings the
// browser, and ends the connection when the login session ends.
func (s *Server) wsPush(ctx context.Context, c *websocket.Conn, send func(context.Context, any) error, r *http.Request, sess *session.Session) {
	// The USB gadget can start after the connection, so the LED
	// subscription starts when the HID controller is there.
	var leds <-chan hid.LEDs
	unsub := func() {}
	defer func() { unsub() }()
	subscribe := func() {
		if h := s.parts().HID; leds == nil && h != nil {
			leds, unsub = h.SubscribeLEDs()
		}
	}
	subscribe()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	ping := time.NewTicker(20 * time.Second)
	defer ping.Stop()
	check := time.NewTicker(s.recheck)
	defer check.Stop()
	if err := send(ctx, map[string]any{"t": keyStatus, keyStatus: s.status()}); err != nil {
		return
	}
	for {
		select {
		case <-ctx.Done():
			return
		case l := <-leds:
			if send(ctx, map[string]any{"t": "leds", "leds": l}) != nil {
				return
			}
		case <-tick.C:
			subscribe()
			if send(ctx, map[string]any{"t": keyStatus, keyStatus: s.status()}) != nil {
				return
			}
		case <-check.C:
			if !s.sessionStillValid(ctx, r, sess) {
				_ = c.Close(websocket.StatusPolicyViolation, "session expired")
				return
			}
		case <-ping.C:
			pctx, pcancel := context.WithTimeout(ctx, 10*time.Second)
			err := c.Ping(pctx)
			pcancel()
			if err != nil {
				return
			}
		}
	}
}

// wsHID applies one keyboard or mouse message. Errors are ignored: a
// dropped event must not end the connection.
func wsHID(h *hid.Controller, m wsIn) {
	switch m.T {
	case "k":
		_ = h.Key(m.Code, m.Down)
	case "m":
		_ = h.AbsMove(m.X, m.Y)
	case "b":
		_ = h.AbsButtons(m.B)
	case "w":
		_ = h.Wheel(m.DY, m.DX)
	case "r":
		_ = h.RelMove(m.DX, m.DY, m.B)
	case "release":
		_ = h.ReleaseAll()
	}
}

func cookieValue(r *http.Request) string {
	c, err := r.Cookie(CookieName)
	if err != nil {
		return ""
	}
	return c.Value
}
