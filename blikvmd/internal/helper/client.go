package helper

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// Caller sends a request to the helper. file, if not nil, is passed along
// with the request.
type Caller interface {
	Call(ctx context.Context, op string, args any, file *os.File, out any) error
}

// Error is a failed call.
type Error struct {
	Code  string
	Msg   string
	Retry int
}

func (e *Error) Error() string { return e.Msg }

// ErrUnavailable is returned when the helper is not running.
var ErrUnavailable = errors.New("the settings helper is not running")

// Client talks to the helper over its socket.
type Client struct {
	Path    string
	Timeout time.Duration
}

func encodeReq(op string, args any) ([]byte, error) {
	var raw json.RawMessage
	if args != nil {
		b, err := json.Marshal(args)
		if err != nil {
			return nil, err
		}
		raw = b
	}
	b, err := json.Marshal(Request{Op: op, Args: raw})
	if err != nil {
		return nil, err
	}
	if len(b) > MaxRequest {
		return nil, errors.New("request too large")
	}
	return append(b, '\n'), nil
}

func decodeResp(r Response, out any) error {
	if !r.OK {
		return &Error{Code: r.Code, Msg: r.Error, Retry: r.Retry}
	}
	if out != nil && len(r.Result) > 0 {
		return json.Unmarshal(r.Result, out)
	}
	return nil
}

// Call implements Caller.
func (c *Client) Call(ctx context.Context, op string, args any, file *os.File, out any) error {
	req, err := encodeReq(op, args)
	if err != nil {
		return err
	}
	path := c.Path
	if path == "" {
		path = SocketPath
	}
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, unix.ECONNREFUSED) {
			return ErrUnavailable
		}
		return fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	defer conn.Close()
	uc, ok := conn.(*net.UnixConn)
	if !ok {
		return fmt.Errorf("helper: %T is not a Unix socket connection", conn)
	}
	t := c.Timeout
	if t == 0 {
		t = 60 * time.Second
	}
	deadline := time.Now().Add(t)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	_ = uc.SetDeadline(deadline)
	var oob []byte
	if file != nil {
		oob = unix.UnixRights(int(file.Fd()))
	}
	if _, _, err := uc.WriteMsgUnix(req, oob, nil); err != nil {
		return err
	}
	line, err := bufio.NewReaderSize(uc, 64<<10).ReadBytes('\n')
	if err != nil {
		return fmt.Errorf("helper: %w", err)
	}
	var r Response
	if err := json.Unmarshal(line, &r); err != nil {
		return fmt.Errorf("helper: %w", err)
	}
	return decodeResp(r, out)
}

// Local calls a Helper in the same process, for a daemon that runs as root.
type Local struct{ H *Helper }

// Call implements Caller.
func (l Local) Call(ctx context.Context, op string, args any, file *os.File, out any) error {
	req, err := encodeReq(op, args)
	if err != nil {
		return err
	}
	var r Request
	if err := json.Unmarshal(req, &r); err != nil {
		return err
	}
	var f *os.File
	if file != nil {
		fd, err := unix.Dup(int(file.Fd()))
		if err != nil {
			return err
		}
		f = os.NewFile(uintptr(fd), file.Name())
	}
	resp, after := l.H.Handle(ctx, r, f)
	if after != nil {
		go after()
	}
	return decodeResp(resp, out)
}
