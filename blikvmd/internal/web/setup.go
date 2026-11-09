package web

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/USA-RedDragon/blikvm/blikvmd/internal/auth"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/helper"
)

// MinPasswordLen is the shortest password the setup page accepts.
const MinPasswordLen = helper.MinPassword

// Wrong setup codes are limited for all clients together, because an
// attacker on the LAN can change IP addresses:
//   - at most one attempt every setupInterval,
//   - after setupMaxFails wrong codes the code is replaced and attempts
//     pause for setupCooldown, doubling up to setupMaxCooldown.
//
// With 5 guesses per code of 23^5 the chance per code is about 1 in 1.3
// million, and the cooldown keeps an attacker to at most about 240
// guesses a day. Per client IP the login limiter rules apply as well.
const (
	setupInterval    = 2 * time.Second
	setupMaxFails    = 5
	setupCooldown    = time.Minute
	setupMaxCooldown = 30 * time.Minute
	// SetupRotate is how long a setup code lives. After rotation the
	// previous code still works for setupGrace, so someone typing it is
	// not cut off; those attempts count against the same limits.
	SetupRotate = 3 * time.Minute
	setupGrace  = 30 * time.Second
)

// SetupCode returns the current setup code while no password is set, and
// "" once one is. The first call without a password creates the code and
// logs it. The code lives only in memory and is never sent over HTTP.
func (s *Server) SetupCode(ctx context.Context) string {
	code, _ := s.SetupState(ctx)
	return code
}

// SetupState returns the setup code and when it will be replaced.
func (s *Server) SetupState(ctx context.Context) (string, time.Time) {
	if st, err := s.authState(ctx); err != nil || st.HasPassword {
		if err == nil {
			s.clearSetup()
		}
		return "", time.Time{}
	}
	s.setupMu.Lock()
	defer s.setupMu.Unlock()
	s.rotateLocked()
	return s.setupCode, s.setupCreated.Add(SetupRotate)
}

func (s *Server) rotateLocked() {
	now := s.now()
	switch {
	case s.setupCode == "":
		s.newSetupCodeLocked("no password is set")
	case now.Sub(s.setupCreated) >= SetupRotate:
		prev := s.setupCode
		s.newSetupCodeLocked("the code expired")
		s.setupPrev, s.setupPrevUntil = prev, now.Add(setupGrace)
	}
}

func (s *Server) newSetupCodeLocked(why string) {
	s.setupCode = auth.NewSetupCode()
	s.setupCreated = s.now()
	s.setupPrev = ""
	s.d.Log.Warn("setup required: open the web UI and enter the setup code", "code", s.setupCode, "reason", why)
	if s.d.SetupChanged != nil {
		go s.d.SetupChanged()
	}
}

func (s *Server) clearSetup() {
	s.setupMu.Lock()
	had := s.setupCode != ""
	s.setupCode, s.setupPrev = "", ""
	s.setupMu.Unlock()
	if had && s.d.SetupChanged != nil {
		go s.d.SetupChanged()
	}
}

func (s *Server) serveSetupMode(w http.ResponseWriter, r *http.Request) {
	s.SetupCode(r.Context())
	switch {
	case r.URL.Path == "/api/setup" && r.Method == http.MethodGet:
		st, _ := s.authState(r.Context())
		writeJSON(w, http.StatusOK, map[string]any{"required": true, "min_password": MinPasswordLen, "code_length": auth.SetupCodeLen, "user": st.User})
	case r.URL.Path == "/api/setup" && r.Method == http.MethodPost:
		s.handleSetup(w, r)
	case r.URL.Path == "/api/setup":
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
	case strings.HasPrefix(r.URL.Path, "/api/"):
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "setup required", "setup": true})
	case r.Method == http.MethodGet || r.Method == http.MethodHead:
		s.mux.ServeHTTP(w, r)
	default:
		writeErr(w, http.StatusServiceUnavailable, "setup required")
	}
}

func (s *Server) handleSetup(w http.ResponseWriter, r *http.Request) {
	if !sameOrigin(r) {
		writeErr(w, http.StatusForbidden, "cross-origin request refused")
		return
	}
	if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		writeErr(w, http.StatusUnsupportedMediaType, "JSON required")
		return
	}
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(10 * time.Second))
	var req struct {
		Code     string `json:"code"`
		User     string `json:"user"`
		Password string `json:"password"`
		Confirm  string `json:"confirm"`
	}
	if err := readJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad request")
		return
	}
	switch {
	case !auth.ValidUser(req.User):
		writeErr(w, http.StatusBadRequest, "user names may contain only letters, digits, '.', '_' and '-'")
		return
	case len(req.Password) < MinPasswordLen:
		writeErr(w, http.StatusBadRequest, "the password must have at least 8 characters")
		return
	case helper.CheckPasswordText(req.Password) != nil:
		writeErr(w, http.StatusBadRequest, helper.CheckPasswordText(req.Password).Error())
		return
	case req.Password != req.Confirm:
		writeErr(w, http.StatusBadRequest, "the passwords do not match")
		return
	}
	if st, err := s.authState(r.Context()); err != nil || req.User != st.User {
		writeErr(w, http.StatusBadRequest, "the user name must be "+st.User)
		return
	}
	ip := clientIP(r)
	tooMany := func(wait time.Duration) {
		w.Header().Set("Retry-After", itoa(int(wait.Seconds())+1))
		writeErr(w, http.StatusTooManyRequests, "too many setup attempts; wait, then read the code from the screen again")
	}
	if ok, wait := s.setupIP.Attempt(ip); !ok {
		tooMany(wait)
		return
	}

	s.setupMu.Lock()
	defer s.setupMu.Unlock()
	s.forgetAuth()
	if s.passwordSet(r.Context()) || s.setupCode == "" {
		writeErr(w, http.StatusNotFound, "setup is already done")
		return
	}
	s.rotateLocked()
	now := s.now()
	if now.Before(s.setupNext) {
		tooMany(s.setupNext.Sub(now))
		return
	}
	s.setupNext = now.Add(setupInterval)
	match := auth.SetupCodeMatches(req.Code, s.setupCode) ||
		(s.setupPrev != "" && now.Before(s.setupPrevUntil) && auth.SetupCodeMatches(req.Code, s.setupPrev))
	if !match {
		s.setupFails++
		s.d.Log.Warn("wrong setup code", "ip", ip, "fails_for_this_code", s.setupFails)
		if s.setupFails >= setupMaxFails {
			s.setupFails = 0
			s.setupWait = min(max(setupCooldown, 2*s.setupWait), setupMaxCooldown)
			s.setupNext = now.Add(s.setupWait)
			s.newSetupCodeLocked("too many wrong setup codes")
		}
		writeErr(w, http.StatusUnauthorized, "wrong setup code")
		return
	}
	err := s.call(r.Context(), helper.OpSetInitial, helper.SetInitialArgs{Password: req.Password}, nil)
	s.forgetAuth()
	if err != nil {
		s.d.Log.Error("setup could not set the password", "err", err)
		helperErr(w, err)
		return
	}
	s.setupIP.Success(ip)
	s.setupCode, s.setupPrev, s.setupFails, s.setupWait = "", "", 0, 0
	if s.d.SetupChanged != nil {
		go s.d.SetupChanged()
	}
	s.d.Log.Info("setup done: password set from the web UI", "user", req.User, "ip", ip)
	writeJSON(w, http.StatusCreated, map[string]any{"ok": true, "user": req.User})
}
