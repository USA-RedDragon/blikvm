package web

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/USA-RedDragon/blikvm/blikvmd/internal/clock"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/hid"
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
}

func (s *Server) handleWS(w http.ResponseWriter, r *http.Request) {
	sess := sessionFrom(r)
	if !sameOrigin(r) || !sess.CheckCSRF(r.URL.Query().Get("csrf")) {
		writeErr(w, http.StatusForbidden, "CSRF check failed")
		return
	}
	c, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer c.CloseNow()
	c.SetReadLimit(4096)
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	s.d.Log.Info("websocket connected", "ip", clientIP(r), "user", sess.User)
	defer s.d.Log.Info("websocket closed", "ip", clientIP(r))

	send := func(v any) error {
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
		var leds <-chan hid.LEDs
		if s.d.HID != nil {
			ch, unsub := s.d.HID.SubscribeLEDs()
			defer unsub()
			leds = ch
		}
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		ping := time.NewTicker(20 * time.Second)
		defer ping.Stop()
		check := time.NewTicker(s.recheck)
		defer check.Stop()
		if err := send(map[string]any{"t": "status", "status": s.status()}); err != nil {
			return
		}
		for {
			select {
			case <-ctx.Done():
				return
			case l := <-leds:
				if send(map[string]any{"t": "leds", "leds": l}) != nil {
					return
				}
			case <-tick.C:
				if send(map[string]any{"t": "status", "status": s.status()}) != nil {
					return
				}
			case <-check.C:
				if !s.sessionStillValid(r, sess) {
					c.Close(websocket.StatusPolicyViolation, "session expired")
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
	}()

	if s.d.HID != nil {
		defer s.d.HID.ReleaseAll()
	}
	for {
		_, data, err := c.Read(ctx)
		if err != nil {
			return
		}
		if !s.sessionStillValid(r, sess) {
			c.Close(websocket.StatusPolicyViolation, "session expired")
			return
		}
		var m wsIn
		if json.Unmarshal(data, &m) != nil {
			continue
		}
		if m.T == "ping" {
			if send(map[string]any{"t": "pong", "id": m.ID, "server_us": clock.NowMicros()}) != nil {
				return
			}
			continue
		}
		if s.d.HID == nil {
			continue
		}
		h := s.d.HID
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
}

func cookieValue(r *http.Request) string {
	c, err := r.Cookie(CookieName)
	if err != nil {
		return ""
	}
	return c.Value
}
