// SPDX-License-Identifier: MIT

package csms

import (
	"net"
	"syscall"
	"time"
)

// tcpUserTimeout is TCP_USER_TIMEOUT (linux/tcp.h), the same on every architecture.
const tcpUserTimeout = 0x12

// setUserTimeout bounds how long data the peer of a TCP connection does not acknowledge
// keeps the connection open (TCP_USER_TIMEOUT): without it, the kernel retransmits for
// about 15 minutes.
func setUserTimeout(conn net.Conn, d time.Duration) {
	sc, ok := conn.(syscall.Conn)
	if !ok {
		return
	}
	raw, err := sc.SyscallConn()
	if err != nil {
		return
	}
	_ = raw.Control(func(fd uintptr) {
		_ = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_TCP, tcpUserTimeout, int(d.Milliseconds()))
	})
}
