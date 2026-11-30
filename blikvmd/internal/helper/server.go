package helper

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// Handle runs one request. file is a descriptor passed with the request
// (only OpUpdateInstall takes one); Handle owns it. after runs once the
// response is sent, for actions that may end the caller, such as a restart.
func (h *Helper) Handle(ctx context.Context, req Request, file *os.File) (resp Response, after func()) {
	if file != nil && req.Op != OpUpdateInstall {
		file.Close()
		return errResp(invalidf("this op takes no file")), nil
	}
	result, after, err := h.dispatch(ctx, req, file)
	if err != nil {
		return errResp(err), nil
	}
	resp.OK = true
	if result != nil {
		b, err := json.Marshal(result)
		if err != nil {
			return errResp(fmt.Errorf("encoding the result: %w", err)), after
		}
		resp.Result = b
	}
	return resp, after
}

func errResp(err error) Response {
	r := Response{Error: err.Error(), Code: CodeInternal}
	var oe opError
	var le limitedError
	switch {
	case errors.As(err, &le):
		r.Code, r.Retry = CodeLimited, int(le.wait.Seconds())+1
	case errors.Is(err, errWrongPassword):
		r.Code = CodeDenied
	case errors.As(err, &oe):
		r.Code = oe.code
	}
	return r
}

func (h *Helper) dispatch(ctx context.Context, req Request, file *os.File) (any, func(), error) {
	switch req.Op {
	case OpAuthState:
		st, err := h.authState()
		return st, nil, err
	case OpVerify:
		var a VerifyArgs
		if err := decodeArgs(req.Args, &a); err != nil {
			return nil, nil, err
		}
		if err := h.checkPassword(ctx, a.User, a.Password); err != nil {
			return nil, nil, err
		}
		st, err := h.authState()
		return st, nil, err
	case OpUpdateStatus:
		return h.updateStatus(), nil, nil
	case OpJPEGTables:
		var a JPEGTablesArgs
		if err := decodeArgs(req.Args, &a); err != nil {
			return nil, nil, err
		}
		return nil, nil, h.jpegTables(ctx, a)
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	switch req.Op {
	case OpGet:
		return h.get(), nil, nil
	case OpSetInitial, OpChangePassword:
		st, err := h.dispatchPassword(ctx, req)
		return st, nil, err
	case OpSetWiFi, OpSetRegion, OpSetNetwork, OpConfirmNetwork, OpRevertNetwork:
		return h.dispatchNetwork(ctx, req)
	case OpSetSSH, OpAddKey, OpRemoveKey:
		after, err := h.dispatchSSH(ctx, req)
		return nil, after, err
	case OpSetDevice, OpSetAdvanced, OpUpdateInstall, OpReboot, OpPoweroff, OpFactoryReset:
		return h.dispatchSystem(ctx, req, file)
	}
	return nil, nil, invalidf("unknown op %q", req.Op)
}

func (h *Helper) dispatchPassword(ctx context.Context, req Request) (AuthState, error) {
	switch req.Op {
	case OpSetInitial:
		var a SetInitialArgs
		if err := decodeArgs(req.Args, &a); err != nil {
			return AuthState{}, err
		}
		st, err := h.authState()
		if err != nil {
			return AuthState{}, err
		}
		if st.HasPassword {
			return AuthState{}, opError{CodeDenied, errors.New("a password is already set")}
		}
		if err := h.setPassword(ctx, a.Password); err != nil {
			return AuthState{}, err
		}
		h.log.Warn("initial password set from the web UI setup", "user", st.User)
	case OpChangePassword:
		var a ChangePasswordArgs
		if err := decodeArgs(req.Args, &a); err != nil {
			return AuthState{}, err
		}
		if err := CheckPasswordText(a.New); err != nil {
			return AuthState{}, invalid(err)
		}
		if err := h.requirePassword(ctx, a.Current); err != nil {
			return AuthState{}, err
		}
		if err := h.setPassword(ctx, a.New); err != nil {
			return AuthState{}, err
		}
		h.log.Warn("password changed from the web UI")
	default:
		return AuthState{}, invalidf("unknown op %q", req.Op)
	}
	return h.authState()
}

func (h *Helper) dispatchNetwork(ctx context.Context, req Request) (any, func(), error) {
	switch req.Op {
	case OpSetWiFi:
		var a SetWiFiArgs
		if err := decodeArgs(req.Args, &a); err != nil {
			return nil, nil, err
		}
		after, err := h.setWiFi(ctx, a)
		return nil, after, err
	case OpSetRegion:
		var a SetRegionArgs
		if err := decodeArgs(req.Args, &a); err != nil {
			return nil, nil, err
		}
		wifi, err := h.setRegion(ctx, a)
		if err != nil || !wifi {
			return nil, nil, err
		}
		return nil, later(ctx, h.restartWiFi), nil
	case OpSetNetwork:
		var a SetNetworkArgs
		if err := decodeArgs(req.Args, &a); err != nil {
			return nil, nil, err
		}
		p, after, err := h.setNetwork(ctx, a)
		return p, after, err
	case OpConfirmNetwork:
		if err := decodeArgs(req.Args, &struct{}{}); err != nil {
			return nil, nil, err
		}
		return nil, nil, h.confirmNetwork()
	case OpRevertNetwork:
		if err := decodeArgs(req.Args, &struct{}{}); err != nil {
			return nil, nil, err
		}
		apply, err := h.revertNetwork(ctx)
		if err != nil {
			return nil, nil, err
		}
		return nil, func() {
			h.mu.Lock()
			defer h.mu.Unlock()
			apply()
		}, nil
	}
	return nil, nil, invalidf("unknown op %q", req.Op)
}

func (h *Helper) dispatchSSH(ctx context.Context, req Request) (func(), error) {
	switch req.Op {
	case OpSetSSH:
		var a SetSSHArgs
		if err := decodeArgs(req.Args, &a); err != nil {
			return nil, err
		}
		return h.setSSH(ctx, a)
	case OpAddKey:
		var a AddKeyArgs
		if err := decodeArgs(req.Args, &a); err != nil {
			return nil, err
		}
		return nil, h.addKey(ctx, a)
	case OpRemoveKey:
		var a RemoveKeyArgs
		if err := decodeArgs(req.Args, &a); err != nil {
			return nil, err
		}
		return nil, h.removeKey(ctx, a)
	}
	return nil, invalidf("unknown op %q", req.Op)
}

func (h *Helper) dispatchSystem(ctx context.Context, req Request, file *os.File) (any, func(), error) {
	switch req.Op {
	case OpSetDevice:
		var a SetDeviceArgs
		if err := decodeArgs(req.Args, &a); err != nil {
			return nil, nil, err
		}
		r, after, err := h.setDevice(ctx, a)
		return r, after, err
	case OpSetAdvanced:
		var a SetAdvancedArgs
		if err := decodeArgs(req.Args, &a); err != nil {
			return nil, nil, err
		}
		r, after, err := h.setAdvanced(ctx, a)
		return r, after, err
	case OpUpdateInstall:
		var a Password
		if err := decodeArgs(req.Args, &a); err != nil {
			if file != nil {
				file.Close()
			}
			return nil, nil, err
		}
		return nil, nil, h.startUpdate(ctx, a, file)
	case OpReboot, OpPoweroff:
		var a ConfirmArgs
		if err := decodeArgs(req.Args, &a); err != nil {
			return nil, nil, err
		}
		cmd := "/sbin/reboot"
		if req.Op == OpPoweroff {
			cmd = "/sbin/poweroff"
		}
		after, err := h.power(ctx, a, cmd)
		return nil, after, err
	case OpFactoryReset:
		var a FactoryResetArgs
		if err := decodeArgs(req.Args, &a); err != nil {
			return nil, nil, err
		}
		after, err := h.factoryReset(ctx, a)
		return nil, after, err
	}
	return nil, nil, invalidf("unknown op %q", req.Op)
}

// Server accepts connections on a Unix socket and serves one request per
// connection, from the allowed user IDs only.
type Server struct {
	H *Helper
	// AllowUID lists the peer user IDs that may connect, besides root.
	AllowUID []int
}

// maxConns is the most connections served at the same time; more wait in
// the accept queue.
const maxConns = 8

// Listen creates the socket at path with owner root and group gid, mode 0660.
func Listen(path string, gid int) (*net.UnixListener, error) {
	if err := os.MkdirAll(dirOf(path), 0o755); err != nil {
		return nil, err
	}
	_ = os.Remove(path)
	old := unix.Umask(0o177)
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	unix.Umask(old)
	if err != nil {
		return nil, err
	}
	ln.SetUnlinkOnClose(true)
	if err := os.Chown(path, -1, gid); err != nil {
		ln.Close()
		return nil, err
	}
	if err := os.Chmod(path, 0o660); err != nil {
		ln.Close()
		return nil, err
	}
	return ln, nil
}

func dirOf(p string) string {
	for i := len(p) - 1; i >= 0; i-- {
		if p[i] == '/' {
			return p[:i]
		}
	}
	return "."
}

// Serve handles connections until ctx ends.
func (s *Server) Serve(ctx context.Context, ln *net.UnixListener) error {
	go func() {
		<-ctx.Done()
		ln.Close()
	}()
	sem := make(chan struct{}, maxConns)
	for {
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			return nil
		}
		c, err := ln.AcceptUnix()
		if err != nil {
			<-sem
			if ctx.Err() != nil {
				return nil //nolint:nilerr // the accept error is the listener closed at shutdown
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() || errors.Is(err, unix.EMFILE) || errors.Is(err, unix.ENFILE) ||
				errors.Is(err, unix.ENOBUFS) || errors.Is(err, unix.ENOMEM) || errors.Is(err, unix.ECONNABORTED) {
				s.H.log.Warn("helper accept", "err", err)
				time.Sleep(100 * time.Millisecond)
				continue
			}
			return err
		}
		go func() {
			defer func() { <-sem }()
			s.conn(ctx, c)
		}()
	}
}

func (s *Server) allowed(uid int) bool {
	if uid == 0 {
		return true
	}
	for _, u := range s.AllowUID {
		if u == uid {
			return true
		}
	}
	return false
}

func peerUID(c *net.UnixConn) (int, error) {
	raw, err := c.SyscallConn()
	if err != nil {
		return -1, err
	}
	var cred *unix.Ucred
	var cerr error
	if err := raw.Control(func(fd uintptr) {
		cred, cerr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	}); err != nil {
		return -1, err
	}
	if cerr != nil {
		return -1, cerr
	}
	return int(cred.Uid), nil
}

func (s *Server) conn(ctx context.Context, c *net.UnixConn) {
	defer c.Close()
	uid, err := peerUID(c)
	if err != nil || !s.allowed(uid) {
		s.H.log.Warn("helper connection refused", "uid", uid, "err", err)
		return
	}
	_ = c.SetDeadline(time.Now().Add(30 * time.Second))
	line, file, err := readRequest(c)
	if err != nil {
		if file != nil {
			file.Close()
		}
		s.respond(c, errResp(invalidf("bad request: %v", err)))
		return
	}
	var req Request
	dec := json.NewDecoder(bytes.NewReader(line))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		if file != nil {
			file.Close()
		}
		s.respond(c, errResp(invalidf("bad request: %v", err)))
		return
	}
	resp, after := s.H.Handle(ctx, req, file)
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	s.respond(c, resp)
	if after != nil {
		go func() {
			time.Sleep(300 * time.Millisecond)
			after()
		}()
	}
}

// readRequest reads one newline-terminated request of at most MaxRequest
// bytes and at most one passed file descriptor.
func readRequest(c *net.UnixConn) ([]byte, *os.File, error) {
	buf := make([]byte, MaxRequest+1)
	oob := make([]byte, unix.CmsgSpace(4*4))
	var file *os.File
	n := 0
	for {
		m, oobn, _, _, err := c.ReadMsgUnix(buf[n:], oob)
		if oobn > 0 {
			f, ferr := parseRights(oob[:oobn])
			if ferr != nil || file != nil {
				if f != nil {
					f.Close()
				}
				return nil, file, errors.New("unexpected file descriptors")
			}
			file = f
		}
		n += m
		if i := bytes.IndexByte(buf[:n], '\n'); i >= 0 {
			if i != n-1 {
				return nil, file, errors.New("data after the request line")
			}
			return buf[:i], file, nil
		}
		if n > MaxRequest {
			return nil, file, errors.New("request too long")
		}
		if err != nil || m == 0 {
			if err == nil {
				err = io.ErrUnexpectedEOF
			}
			return nil, file, fmt.Errorf("incomplete request: %w", err)
		}
	}
}

func parseRights(oob []byte) (*os.File, error) {
	msgs, err := unix.ParseSocketControlMessage(oob)
	if err != nil {
		return nil, err
	}
	var fds []int
	closeAll := func() {
		for _, fd := range fds {
			unix.Close(fd)
		}
	}
	for _, m := range msgs {
		r, err := unix.ParseUnixRights(&m)
		if err != nil {
			closeAll()
			return nil, err
		}
		fds = append(fds, r...)
	}
	if len(fds) != 1 {
		closeAll()
		return nil, errors.New("expected one file descriptor")
	}
	unix.CloseOnExec(fds[0])
	return os.NewFile(uintptr(fds[0]), "passed"), nil
}

func (s *Server) respond(c net.Conn, r Response) {
	if err := writeResponse(c, r); err != nil {
		s.H.log.Warn("helper response", "err", err)
	}
}

func writeResponse(c net.Conn, r Response) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	_, err = c.Write(append(b, '\n'))
	return err
}
