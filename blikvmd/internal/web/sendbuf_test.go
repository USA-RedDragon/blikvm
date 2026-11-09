package web

import (
	"crypto/tls"
	"net"
	"testing"

	"golang.org/x/sys/unix"
)

func TestSetSendBuffer(t *testing.T) {
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err == nil {
			defer c.Close()
			b := make([]byte, 1)
			_, _ = c.Read(b)
		}
	}()
	var d net.Dialer
	raw, err := d.DialContext(t.Context(), "tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if !setSendBuffer(tls.Client(raw, &tls.Config{}), StreamSendBuffer) {
		t.Fatal("TLS connection not unwrapped")
	}
	tc, ok := raw.(*net.TCPConn)
	if !ok {
		t.Fatalf("dialed a %T, want *net.TCPConn", raw)
	}
	sc, err := tc.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var got int
	var gerr error
	if err := sc.Control(func(fd uintptr) { got, gerr = unix.GetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_SNDBUF) }); err != nil {
		t.Fatal(err)
	}
	if gerr != nil {
		t.Fatal(gerr)
	}
	if got != 2*StreamSendBuffer {
		t.Fatalf("SO_SNDBUF %d, want %d", got, 2*StreamSendBuffer)
	}
	if setSendBuffer("not a conn", 1) {
		t.Fatal("accepted a non-connection")
	}
}
