package web

import (
	"context"
	"encoding/base64"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/USA-RedDragon/blikvm/blikvmd/internal/helper"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/sysconf"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/tlscert"
	"golang.org/x/sys/unix"
)

// MaxUpdate is the largest update bundle upload.
const MaxUpdate = 700 << 20

func (s *Server) settingsRoutes() {
	a := func(h http.HandlerFunc) http.Handler { return s.authed(h) }
	ac := func(h http.HandlerFunc) http.Handler { return s.authed(s.csrf(h)) }
	s.mux.Handle("GET /api/settings", a(s.handleSettingsGet))
	s.mux.Handle("PUT /api/settings/network", ac(s.handleNetworkSet))
	s.mux.Handle("POST /api/settings/network/confirm", ac(s.handleNetworkConfirm))
	s.mux.Handle("POST /api/settings/network/revert", ac(s.handleNetworkRevert))
	s.mux.Handle("PUT /api/settings/wifi", ac(s.handleWiFiSet))
	s.mux.Handle("PUT /api/settings/region", ac(s.handleRegionSet))
	s.mux.Handle("PUT /api/settings/device", ac(s.handleDeviceSet))
	s.mux.Handle("PUT /api/settings/advanced", ac(s.handleAdvancedSet))
	s.mux.Handle("PUT /api/settings/ssh", ac(s.handleSSHSet))
	s.mux.Handle("POST /api/settings/ssh/keys", ac(s.handleKeyAdd))
	s.mux.Handle("POST /api/settings/ssh/keys/remove", ac(s.handleKeyRemove))
	s.mux.Handle("POST /api/settings/password", ac(s.handlePasswordChange))
	s.mux.Handle("PUT /api/settings/tls", ac(s.handleTLSSet))
	s.mux.Handle("POST /api/settings/tls/reset", ac(s.handleTLSReset))
	s.mux.Handle("GET /api/system/update", a(s.handleUpdateStatus))
	s.mux.Handle("PUT /api/system/update", ac(s.handleUpdateUpload))
	s.mux.Handle("POST /api/system/reboot", ac(s.handlePower(helper.OpReboot)))
	s.mux.Handle("POST /api/system/poweroff", ac(s.handlePower(helper.OpPoweroff)))
	s.mux.Handle("POST /api/system/factory-reset", ac(s.handleFactoryReset))
}

type settingsView struct {
	helper.GetResult
	Regions     []string      `json:"regions"`
	TLS         *tlscert.Info `json:"tls,omitempty"`
	Update      any           `json:"update,omitempty"`
	ConfirmMin  int           `json:"confirm_min"`
	ConfirmMax  int           `json:"confirm_max"`
	ConfirmDflt int           `json:"confirm_default"`
}

func (s *Server) handleSettingsGet(w http.ResponseWriter, r *http.Request) {
	var g helper.GetResult
	if err := s.call(r.Context(), helper.OpGet, nil, &g); err != nil {
		helperErr(w, err)
		return
	}
	v := settingsView{GetResult: g, Regions: sysconf.Regions(), ConfirmMin: helper.MinConfirm, ConfirmMax: helper.MaxConfirm, ConfirmDflt: helper.DefaultConfirm}
	if s.d.TLS != nil {
		inf := s.d.TLS.Info()
		v.TLS = &inf
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *Server) simple(w http.ResponseWriter, r *http.Request, op string, args any, out any) bool {
	if err := readJSON(r, args); err != nil {
		writeErr(w, http.StatusBadRequest, "bad request: "+err.Error())
		return false
	}
	if err := s.call(r.Context(), op, args, out); err != nil {
		helperErr(w, err)
		return false
	}
	s.d.Log.Info("settings changed", "op", op, "user", sessionFrom(r).User, "ip", clientIP(r))
	return true
}

func (s *Server) handleNetworkSet(w http.ResponseWriter, r *http.Request) {
	var p helper.Pending
	if s.simple(w, r, helper.OpSetNetwork, &helper.SetNetworkArgs{}, &p) {
		writeJSON(w, http.StatusOK, p)
	}
}

// ConfirmInterface is the interface whose IPv4 address must carry the
// request that keeps a network change.
const ConfirmInterface = "eth0"

// onConfirmInterface reports whether ip is an IPv4 address that
// ConfirmInterface has now. Loopback (an SSH tunnel), Wi-Fi and IPv6
// addresses survive a broken wired IPv4 setup, so they do not count.
func onConfirmInterface(ip net.IP) bool {
	if ip.To4() == nil || ip.IsLoopback() {
		return false
	}
	ifc, err := net.InterfaceByName(ConfirmInterface)
	if err != nil {
		return false
	}
	addrs, err := ifc.Addrs()
	if err != nil {
		return false
	}
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.Equal(ip) {
			return true
		}
	}
	return false
}

// handleNetworkConfirm keeps a pending network change. It is accepted only
// on a connection that the browser opened after the change was applied, to
// an address the box has now, which shows that the new settings work.
func (s *Server) handleNetworkConfirm(w http.ResponseWriter, r *http.Request) {
	var g helper.GetResult
	if err := s.call(r.Context(), helper.OpGet, nil, &g); err != nil {
		helperErr(w, err)
		return
	}
	if g.Pending == nil {
		writeErr(w, http.StatusNotFound, "no network change is waiting for confirmation")
		return
	}
	ci, ok := connFrom(r)
	if !ok {
		writeErr(w, http.StatusConflict, "cannot tell which connection this request came on")
		return
	}
	var local net.IP
	if ta, ok := ci.c.LocalAddr().(*net.TCPAddr); ok {
		local = ta.IP
	}
	addrOK := s.confirmAddr
	if addrOK == nil {
		addrOK = onConfirmInterface
	}
	if !ci.at.After(g.Pending.Applied) || local == nil || !addrOK(local) {
		writeErr(w, http.StatusConflict, "confirm from a page opened after the change, over the wired network: reload this page at the new address, then confirm")
		return
	}
	if err := s.call(r.Context(), helper.OpConfirmNetwork, struct{}{}, nil); err != nil {
		helperErr(w, err)
		return
	}
	s.d.Log.Info("network change confirmed", "user", sessionFrom(r).User, "ip", clientIP(r), "local", local.String())
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleNetworkRevert(w http.ResponseWriter, r *http.Request) {
	if s.simple(w, r, helper.OpRevertNetwork, &struct{}{}, nil) {
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}
}

func (s *Server) handleWiFiSet(w http.ResponseWriter, r *http.Request) {
	if s.simple(w, r, helper.OpSetWiFi, &helper.SetWiFiArgs{}, nil) {
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}
}

func (s *Server) handleRegionSet(w http.ResponseWriter, r *http.Request) {
	if s.simple(w, r, helper.OpSetRegion, &helper.SetRegionArgs{}, nil) {
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}
}

func (s *Server) handleDeviceSet(w http.ResponseWriter, r *http.Request) {
	var res helper.SetDeviceResult
	if s.simple(w, r, helper.OpSetDevice, &helper.SetDeviceArgs{}, &res) {
		writeJSON(w, http.StatusOK, res)
	}
}

func (s *Server) handleAdvancedSet(w http.ResponseWriter, r *http.Request) {
	var res helper.SetDeviceResult
	if s.simple(w, r, helper.OpSetAdvanced, &helper.SetAdvancedArgs{}, &res) {
		writeJSON(w, http.StatusOK, res)
	}
}

func (s *Server) sensitiveJSON(w http.ResponseWriter, r *http.Request, op string, args any) bool {
	if err := readJSON(r, args); err != nil {
		writeErr(w, http.StatusBadRequest, "bad request: "+err.Error())
		return false
	}
	ok := s.sensitive(w, r, func(ctx context.Context) error { return s.call(ctx, op, args, nil) })
	if ok {
		s.d.Log.Warn("sensitive setting changed", "op", op, "user", sessionFrom(r).User, "ip", clientIP(r))
	}
	return ok
}

func (s *Server) handleSSHSet(w http.ResponseWriter, r *http.Request) {
	if s.sensitiveJSON(w, r, helper.OpSetSSH, &helper.SetSSHArgs{}) {
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}
}

func (s *Server) handleKeyAdd(w http.ResponseWriter, r *http.Request) {
	if s.sensitiveJSON(w, r, helper.OpAddKey, &helper.AddKeyArgs{}) {
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}
}

func (s *Server) handleKeyRemove(w http.ResponseWriter, r *http.Request) {
	if s.sensitiveJSON(w, r, helper.OpRemoveKey, &helper.RemoveKeyArgs{}) {
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}
}

func (s *Server) handlePasswordChange(w http.ResponseWriter, r *http.Request) {
	var req struct {
		helper.ChangePasswordArgs
		Confirm string `json:"confirm"`
	}
	if err := readJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad request")
		return
	}
	if req.New != req.Confirm {
		writeErr(w, http.StatusBadRequest, "the new passwords do not match")
		return
	}
	if err := helper.CheckPasswordText(req.New); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	var st helper.AuthState
	if !s.sensitive(w, r, func(ctx context.Context) error {
		return s.call(ctx, helper.OpChangePassword, req.ChangePasswordArgs, &st)
	}) {
		return
	}
	s.forgetAuth()
	sess := sessionFrom(r)
	tok, ns := s.d.Sessions.Create(sess.User, st.Cred)
	if c, err := r.Cookie(CookieName); err == nil {
		s.d.Sessions.Delete(c.Value)
	}
	http.SetCookie(w, &http.Cookie{
		Name: CookieName, Value: tok, Path: "/", MaxAge: int(s.d.SessionMax.Seconds()),
		Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode,
	})
	s.d.Log.Warn("password changed; other sessions end", "user", sess.User, "ip", clientIP(r))
	writeJSON(w, http.StatusOK, map[string]string{keyUser: ns.User, keyCSRF: ns.CSRF})
}

func (s *Server) tlsOr404(w http.ResponseWriter) bool {
	if s.d.TLS == nil {
		writeErr(w, http.StatusNotFound, "no certificate store")
		return false
	}
	return true
}

func (s *Server) handleTLSSet(w http.ResponseWriter, r *http.Request) {
	if !s.tlsOr404(w) {
		return
	}
	var req struct {
		helper.Password
		Cert string `json:"cert"`
		Key  string `json:"key"`
	}
	if err := readJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad request")
		return
	}
	if _, _, err := tlscert.Validate([]byte(req.Cert), []byte(req.Key), time.Now()); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if !s.checkCurrent(w, r, req.Current) {
		return
	}
	inf, err := s.d.TLS.SetCustom([]byte(req.Cert), []byte(req.Key))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	s.d.Log.Warn("uploaded TLS certificate installed", "subject", inf.Subject, "sha256", inf.SHA256, "user", sessionFrom(r).User)
	writeJSON(w, http.StatusOK, inf)
}

func (s *Server) handleTLSReset(w http.ResponseWriter, r *http.Request) {
	if !s.tlsOr404(w) {
		return
	}
	var req helper.Password
	if err := readJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad request")
		return
	}
	if !s.checkCurrent(w, r, req.Current) {
		return
	}
	inf, err := s.d.TLS.ResetCustom()
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	s.d.Log.Warn("back to the self-signed TLS certificate", "sha256", inf.SHA256, "user", sessionFrom(r).User)
	writeJSON(w, http.StatusOK, inf)
}

func (s *Server) handleUpdateStatus(w http.ResponseWriter, r *http.Request) {
	var st helper.UpdateStatus
	if err := s.call(r.Context(), helper.OpUpdateStatus, nil, &st); err != nil {
		helperErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

// handleUpdateUpload takes an update bundle (a tar of root.sqfs, Image,
// board.dtb and SHA256SUMS) as the request body. The current password
// comes base64-encoded in X-Current-Password and is checked before the
// body is read. The file is handed to the helper as an open descriptor.
func (s *Server) handleUpdateUpload(w http.ResponseWriter, r *http.Request) {
	pwb, err := base64.StdEncoding.DecodeString(r.Header.Get("X-Current-Password"))
	if err != nil || len(pwb) == 0 {
		writeErr(w, http.StatusBadRequest, "the current password is required (X-Current-Password, base64)")
		return
	}
	pw := string(pwb)
	if r.ContentLength <= 0 {
		writeErr(w, http.StatusLengthRequired, "Content-Length is required")
		return
	}
	if r.ContentLength > MaxUpdate {
		writeErr(w, http.StatusRequestEntityTooLarge, "the bundle is too large")
		return
	}
	if !s.checkCurrent(w, r, pw) {
		// Read the body so the browser gets the answer instead of a
		// connection reset in the middle of its upload.
		_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(30 * time.Minute))
		_, _ = io.Copy(io.Discard, http.MaxBytesReader(w, r.Body, r.ContentLength))
		return
	}
	dir := filepath.Join(s.d.DataDir, "update")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	need := 2*r.ContentLength + (32 << 20)
	var st unix.Statfs_t
	if unix.Statfs(dir, &st) == nil && int64(st.Bavail)*st.Bsize < need { //nolint:gosec // a free block count is far below 2^63
		writeErr(w, http.StatusInsufficientStorage, "not enough free space on /data to receive and unpack the bundle")
		return
	}
	if s.d.MSD != nil {
		release, err := s.d.MSD.Reserve(uint64(need))
		if err != nil {
			writeErr(w, http.StatusInsufficientStorage, "not enough free space on /data to receive and unpack the bundle while images upload")
			return
		}
		defer release()
	}
	path := filepath.Join(dir, "upload.tar")
	_ = os.Remove(path)
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer f.Close()
	defer os.Remove(path)
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(30 * time.Minute))
	n, err := io.Copy(f, http.MaxBytesReader(w, r.Body, r.ContentLength))
	if err == nil && n != r.ContentLength {
		err = io.ErrUnexpectedEOF
	}
	if err != nil {
		s.d.Log.Warn("update upload failed", "bytes", n, "err", err)
		writeErr(w, http.StatusBadRequest, "upload failed: "+err.Error())
		return
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if s.d.Helper == nil {
		helperErr(w, errNoHelper)
		return
	}
	if !s.sensitive(w, r, func(ctx context.Context) error {
		return s.d.Helper.Call(ctx, helper.OpUpdateInstall, helper.Password{Current: pw}, f, nil)
	}) {
		return
	}
	s.d.Log.Warn("update bundle uploaded; the helper installs it and reboots", "bytes", n, "user", sessionFrom(r).User, "ip", clientIP(r))
	writeJSON(w, http.StatusAccepted, map[string]any{"ok": true, "bytes": n})
}

func (s *Server) handlePower(op string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.simple(w, r, op, &helper.ConfirmArgs{}, nil) {
			writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
		}
	}
}

func (s *Server) handleFactoryReset(w http.ResponseWriter, r *http.Request) {
	if s.sensitiveJSON(w, r, helper.OpFactoryReset, &helper.FactoryResetArgs{}) {
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}
}
