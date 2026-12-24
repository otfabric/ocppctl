// SPDX-License-Identifier: MIT

//go:build linux

package csms

import (
	"net"
	"syscall"
	"testing"
)

// On Linux, an accepted TCP connection gets the keep-alive and a TCP_USER_TIMEOUT of the
// same 30 s.
func TestUserTimeoutOnAcceptedConnection(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	a := newAdmission(ln, nil, 1, 1, anyAllowed, noRefusal, nil, nil)
	defer func() { _ = a.Close() }()
	c, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	conn, err := a.Accept() // admission has set the options before it hands the connection over
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	raw, err := conn.(*admitted).Conn.(*net.TCPConn).SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range []struct {
		name      string
		opt, want int
	}{
		{"TCP_USER_TIMEOUT", tcpUserTimeout, 30000},
		{"TCP_KEEPIDLE", syscall.TCP_KEEPIDLE, 15},
		{"TCP_KEEPINTVL", syscall.TCP_KEEPINTVL, 5},
		{"TCP_KEEPCNT", syscall.TCP_KEEPCNT, 3},
	} {
		var got int
		var gerr error
		if err := raw.Control(func(fd uintptr) { got, gerr = syscall.GetsockoptInt(int(fd), syscall.IPPROTO_TCP, o.opt) }); err != nil || gerr != nil {
			t.Fatal(err, gerr)
		}
		if got != o.want {
			t.Errorf("%s %d, want %d", o.name, got, o.want)
		}
	}
}
