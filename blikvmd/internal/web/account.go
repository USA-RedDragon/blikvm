package web

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/USA-RedDragon/blikvm/blikvmd/internal/helper"
)

// authCacheTTL is how long the admin account state is reused before the
// helper is asked again. A password change made outside the web UI ends
// existing sessions within this time.
const authCacheTTL = 2 * time.Second

var errNoHelper = errors.New("no settings helper is configured")

func (s *Server) call(ctx context.Context, op string, args, out any) error {
	if s.d.Helper == nil {
		return errNoHelper
	}
	return s.d.Helper.Call(ctx, op, args, nil, out)
}

// authState returns the admin account state from the helper, cached. The
// result is shared by all callers, so the helper call does not end when
// ctx is canceled: one closed request must not cache an error for others.
func (s *Server) authState(ctx context.Context) (helper.AuthState, error) {
	s.authMu.Lock()
	defer s.authMu.Unlock()
	if !s.authAt.IsZero() && time.Since(s.authAt) < authCacheTTL {
		return s.authSt, s.authErr
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	var st helper.AuthState
	err := s.call(ctx, helper.OpAuthState, nil, &st)
	s.authSt, s.authErr, s.authAt = st, err, time.Now()
	return st, err
}

func (s *Server) forgetAuth() {
	s.authMu.Lock()
	s.authAt = time.Time{}
	s.authMu.Unlock()
}

// verify checks a password through the helper.
func (s *Server) verify(ctx context.Context, user, pw string) (helper.AuthState, error) {
	var st helper.AuthState
	err := s.call(ctx, helper.OpVerify, helper.VerifyArgs{User: user, Password: pw}, &st)
	return st, err
}

// helperErr writes the HTTP error for a failed helper call.
func helperErr(w http.ResponseWriter, err error) {
	var he *helper.Error
	if !errors.As(err, &he) {
		writeErr(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	switch he.Code {
	case helper.CodeInvalid:
		writeErr(w, http.StatusBadRequest, he.Msg)
	case helper.CodeDenied:
		writeErr(w, http.StatusForbidden, he.Msg)
	case helper.CodeLimited:
		w.Header().Set("Retry-After", strconv.Itoa(max(1, he.Retry)))
		writeErr(w, http.StatusTooManyRequests, he.Msg)
	case helper.CodeBusy:
		writeErr(w, http.StatusConflict, he.Msg)
	case helper.CodeNotFound:
		writeErr(w, http.StatusNotFound, he.Msg)
	default:
		writeErr(w, http.StatusInternalServerError, he.Msg)
	}
}

// sensitive runs fn, a helper call that carries the current password, with
// the per-IP login limiter: a wrong password counts as a failed login.
// It writes the error response and returns false when fn fails.
func (s *Server) sensitive(w http.ResponseWriter, r *http.Request, fn func(context.Context) error) bool {
	ip := clientIP(r)
	if ok, wait := s.d.Limiter.Attempt(ip); !ok {
		w.Header().Set("Retry-After", itoa(int(wait.Seconds())+1))
		writeErr(w, http.StatusTooManyRequests, "too many wrong passwords; try again later")
		return false
	}
	err := fn(r.Context())
	var he *helper.Error
	if errors.As(err, &he) && he.Code == helper.CodeDenied {
		s.d.Log.Warn("wrong current password", "ip", ip, "path", r.URL.Path)
		writeErr(w, http.StatusForbidden, "the current password is wrong")
		return false
	}
	if err != nil {
		helperErr(w, err)
		return false
	}
	s.d.Limiter.Success(ip)
	return true
}

// checkCurrent verifies the current password for an op that blikvmd does
// itself, such as the TLS certificate.
func (s *Server) checkCurrent(w http.ResponseWriter, r *http.Request, pw string) bool {
	return s.sensitive(w, r, func(ctx context.Context) error {
		_, err := s.verify(ctx, sessionFrom(r).User, pw)
		return err
	})
}
