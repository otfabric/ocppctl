// SPDX-License-Identifier: MIT

//go:build !linux

package csms

import (
	"net"
	"time"
)

// setUserTimeout sets nothing on this platform: data a peer does not acknowledge is bounded
// by writeBound while it is written, and by the pong with --ping-interval.
func setUserTimeout(net.Conn, time.Duration) {}
