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
			c.Read(b)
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
	sc, _ := raw.(*net.TCPConn).SyscallConn()
	var got int
	sc.Control(func(fd uintptr) { got, _ = unix.GetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_SNDBUF) })
	if got != 2*StreamSendBuffer {
		t.Fatalf("SO_SNDBUF %d, want %d", got, 2*StreamSendBuffer)
	}
	if setSendBuffer("not a conn", 1) {
		t.Fatal("accepted a non-connection")
	}
}
