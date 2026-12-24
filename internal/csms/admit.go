// SPDX-License-Identifier: MIT

package csms

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

// maxQueuedHandshakeLogs is how many failed TLS handshakes wait to be logged (--debug);
// past it they are counted and logged together.
const maxQueuedHandshakeLogs = 64

// admissionTimeout bounds a connection from accept until its request is handed to the
// go-ocpp server: the TLS handshake and the request headers, together. Bytes that come
// in do not move it.
var admissionTimeout = 10 * time.Second

// keepAlive is the TCP keep-alive of the accepted connections: a peer that has gone silent
// is detected within about 30 s (15 s idle, then 3 probes 5 s apart), and its connection
// gives its place back. On Linux, data the peer does not acknowledge is bounded by the same
// 30 s (setUserTimeout). --ping-interval may detect it earlier.
var keepAlive = net.KeepAliveConfig{Enable: true, Idle: 15 * time.Second, Interval: 5 * time.Second, Count: 3}

// writeBound bounds each write to an accepted connection (and so to its session): a peer
// that has gone silent while data is on its way to it is detected within it, where TCP
// keep-alive applies to idle connections only. The connection is closed then.
var writeBound = 30 * time.Second

// replacedDrain bounds the end of a session another connection of its station has
// replaced: past it, its connection is closed, whatever its peer does. Its place is given
// back once the go-ocpp server is done with it.
var replacedDrain = 3 * time.Second

// Reasons of the refused events of admission (their source's drop counts go by them too).
const (
	whyNotAllowed  = "not allowed"
	whyConnections = "connections"
)

// admission is the listener of `server start`. It counts each connection from accept
// until the connection is closed or, once its request is handed to the go-ocpp server,
// until the go-ocpp server is done with it (the session included): at most total at a
// time, of which one source (sourceOf: an IPv4 address, an IPv6 /64, or one source for
// the addresses that are not IP addresses) has at most share. A connection from an
// address --allow refuses, or past the total or its source's share, is closed at once
// and reported as a refused event. A connection that is not handed over within
// admissionTimeout of its accept is closed. With TLS, the handshake runs on a goroutine
// of the connection, and only a connection whose handshake has completed reaches the
// http.Server.
type admission struct {
	raw          net.Listener
	tls          *tls.Config // nil: no TLS
	timeout      time.Duration
	total, share int
	// allowed tells whether --allow admits a remote address; refused reports a connection
	// closed at accept (output.offer: it never waits).
	allowed func(remote string) bool
	refused func(remote, why, reason string)
	// debug, when not nil, logs the failed handshakes (--debug), from a goroutine of its
	// own until the listener is closed; overflow counts those that did not fit in logs.
	debug    *log.Logger
	logs     chan string
	overflow atomic.Int64
	// warn, when not nil, writes a warning; keepAliveWarn makes the one about a keep-alive
	// the platform cannot set in full come once.
	warn          func(msg string)
	keepAliveWarn sync.Once

	// ctx ends when the listener is closed, and with it the handshakes in progress.
	ctx    context.Context
	cancel context.CancelFunc
	// out carries what the http.Server accepts: an admitted connection, or an error of
	// the listener.
	out       chan accepted
	closeOnce sync.Once
	closeErr  error
	// accepting is closed when accept has returned.
	accepting chan struct{}

	mu       sync.Mutex
	count    int
	bySource map[string]int
	// cut counts the replaced sessions whose connection was closed at replacedDrain.
	cut atomic.Int64
}

type accepted struct {
	conn net.Conn
	err  error
}

// newAdmission starts accepting on raw. tlsCfg is nil without TLS.
func newAdmission(raw net.Listener, tlsCfg *tls.Config, total, share int, allowed func(string) bool,
	refused func(remote, why, reason string), debug *log.Logger, warn func(string)) *admission {
	if tlsCfg != nil {
		tlsCfg = tlsCfg.Clone()
		tlsCfg.NextProtos = []string{"http/1.1"}
	}
	ctx, cancel := context.WithCancel(context.Background())
	a := &admission{
		raw: raw, tls: tlsCfg, timeout: admissionTimeout, total: total, share: share, allowed: allowed, refused: refused, debug: debug, warn: warn,
		ctx: ctx, cancel: cancel, out: make(chan accepted), accepting: make(chan struct{}), bySource: map[string]int{},
	}
	if debug != nil && tlsCfg != nil {
		a.logs = make(chan string, maxQueuedHandshakeLogs)
		go a.log()
	}
	go a.accept()
	return a
}

// Accept implements net.Listener.
func (a *admission) Accept() (net.Conn, error) {
	select {
	case r := <-a.out:
		return r.conn, r.err
	case <-a.ctx.Done():
		return nil, net.ErrClosed
	}
}

// Close implements net.Listener: it closes the listener, ends the handshakes in progress
// and returns once no connection is accepted any more. The connections the http.Server
// has are its own.
func (a *admission) Close() error {
	a.closeOnce.Do(func() {
		a.cancel()
		a.closeErr = a.raw.Close()
		<-a.accepting
	})
	return a.closeErr
}

// Addr implements net.Listener.
func (a *admission) Addr() net.Addr { return a.raw.Addr() }

// accept admits the connections of the listener until it is closed.
func (a *admission) accept() {
	defer close(a.accepting)
	for {
		conn, err := a.raw.Accept()
		if err != nil {
			select {
			case a.out <- accepted{err: err}:
			case <-a.ctx.Done():
				return
			}
			if errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		ac := a.admit(conn)
		switch {
		case ac == nil:
		case a.tls != nil:
			go a.handshake(ac)
		default:
			a.handOver(ac)
		}
	}
}

// admit counts conn if --allow admits its address and the total and its source's share
// have room, and closes it otherwise.
func (a *admission) admit(conn net.Conn) *admitted {
	remote := conn.RemoteAddr().String()
	if !a.allowed(remote) {
		_ = conn.Close()
		a.refused(remote, whyNotAllowed, "address not allowed (connection closed at accept)")
		return nil
	}
	src := sourceOf(remote)
	a.mu.Lock()
	full := a.count >= a.total || a.bySource[src] >= a.share
	if !full {
		a.count++
		a.bySource[src]++
	}
	a.mu.Unlock()
	if full {
		_ = conn.Close()
		a.refused(remote, whyConnections, "too many connections (connection closed at accept)")
		return nil
	}
	a.setKeepAlive(conn)
	ac := &admitted{Conn: conn, a: a, src: src, deadline: time.Now().Add(a.timeout)}
	_ = conn.SetDeadline(ac.deadline)
	return ac
}

// keepAliver is a connection with TCP keep-alive (*net.TCPConn).
type keepAliver interface {
	SetKeepAliveConfig(net.KeepAliveConfig) error
}

// setKeepAlive sets keepAlive on conn when it has TCP keep-alive, and on Linux its
// TCP_USER_TIMEOUT. A platform that cannot set every value (OpenBSD sets none per
// connection; Windows before 10 version 1709 cannot set Count) keeps its own for those, and
// the first such connection is warned about, off the goroutine that accepts.
func (a *admission) setKeepAlive(conn net.Conn) {
	k, ok := conn.(keepAliver)
	if !ok {
		return
	}
	if err := k.SetKeepAliveConfig(keepAlive); err != nil {
		partial := keepAlive
		partial.Count = -1
		if k.SetKeepAliveConfig(partial) != nil {
			_ = k.SetKeepAliveConfig(net.KeepAliveConfig{Enable: true, Idle: -1, Interval: -1, Count: -1})
		}
		a.keepAliveWarn.Do(func() {
			if a.warn != nil {
				go a.warn(fmt.Sprintf("ocppctl: the TCP keep-alive could not be set in full, the system's own values apply to what it cannot set (%v); --ping-interval bounds the detection of a silent station\n", err))
			}
		})
	}
	setUserTimeout(conn, keepAlive.Idle+time.Duration(keepAlive.Count)*keepAlive.Interval)
}

// leave gives back the place of a connection of src.
func (a *admission) leave(src string) {
	a.mu.Lock()
	a.count--
	if a.bySource[src]--; a.bySource[src] == 0 {
		delete(a.bySource, src)
	}
	a.mu.Unlock()
}

// handOver gives conn to the http.Server, or closes it when the listener is closed.
func (a *admission) handOver(ac *admitted) {
	var conn net.Conn = ac
	if a.tls != nil {
		conn = ac.tc
	}
	select {
	case a.out <- accepted{conn: conn}:
	case <-a.ctx.Done():
		_ = conn.Close()
	}
}

// handshake runs the TLS handshake of ac, within its deadline, and hands the connection to
// the http.Server. The context of the handshake closes the connection when the listener
// is closed (crypto/tls); the tls.Config of `server start` has no callback.
func (a *admission) handshake(ac *admitted) {
	ac.tc = tls.Server(ac, a.tls)
	if err := ac.tc.HandshakeContext(a.ctx); err != nil {
		_ = ac.tc.Close()
		a.logFailed(fmt.Sprintf("TLS handshake error from %s: %v", ac.RemoteAddr(), err))
		return
	}
	a.handOver(ac)
}

// logFailed queues a line for the log of failed handshakes, or counts it when the queue is
// full.
func (a *admission) logFailed(line string) {
	if a.logs == nil {
		return
	}
	select {
	case a.logs <- line:
	default:
		a.overflow.Add(1)
	}
}

// log writes the failed handshakes, off the goroutines that accept and shake hands, until
// the listener is closed.
func (a *admission) log() {
	for {
		select {
		case line := <-a.logs:
			a.debug.Print(line)
			a.logOverflow()
		case <-a.ctx.Done():
			return
		}
	}
}

func (a *admission) logOverflow() {
	if n := a.overflow.Swap(0); n > 0 {
		a.debug.Printf("%d more failed TLS handshakes not logged", n)
	}
}

// admitted is a connection admission counts. Until it is handed to the go-ocpp server, its
// deadlines are at most the one of its admission: the http.Server sets its own, for the
// request headers, and they do not reach past it. Its place is given back once: when it is
// closed, if it was not handed over, and otherwise when the go-ocpp server is done with
// it (done), however long the connection itself has been closed then.
type admitted struct {
	net.Conn
	a        *admission
	src      string
	deadline time.Time
	tc       *tls.Conn // with TLS, the connection the http.Server has

	mu          sync.Mutex
	handed      bool
	released    bool
	closed      bool
	read, write time.Time // the deadlines the http.Server asked for
}

// bound returns t, held to the deadline of the admission while the connection has not
// been handed over (c.mu is held).
func (c *admitted) bound(t time.Time) time.Time {
	if !c.handed && (t.IsZero() || t.After(c.deadline)) {
		return c.deadline
	}
	return t
}

// SetDeadline implements net.Conn.
func (c *admitted) SetDeadline(t time.Time) error {
	if err := c.SetReadDeadline(t); err != nil {
		return err
	}
	return c.SetWriteDeadline(t)
}

// SetReadDeadline implements net.Conn.
func (c *admitted) SetReadDeadline(t time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.read = t
	return c.Conn.SetReadDeadline(c.bound(t))
}

// SetWriteDeadline implements net.Conn.
func (c *admitted) SetWriteDeadline(t time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.write = t
	return c.Conn.SetWriteDeadline(c.bound(t))
}

// Write implements net.Conn: the write ends at writeBound, or sooner at the deadline asked
// for, or the one of the admission; a write that does not end in time closes the
// connection.
func (c *admitted) Write(p []byte) (int, error) {
	c.mu.Lock()
	d := time.Now().Add(writeBound)
	if !c.write.IsZero() && c.write.Before(d) {
		d = c.write
	}
	if !c.handed && c.deadline.Before(d) {
		d = c.deadline
	}
	err := c.Conn.SetWriteDeadline(d)
	c.mu.Unlock()
	if err != nil {
		return 0, err
	}
	n, err := c.Conn.Write(p)
	if errors.Is(err, os.ErrDeadlineExceeded) {
		_ = c.Conn.Close()
	}
	return n, err
}

// Close implements net.Conn: it gives back the place of a connection not handed over.
func (c *admitted) Close() error {
	err := c.Conn.Close()
	c.mu.Lock()
	c.closed = true
	release := !c.handed && !c.released
	c.released = c.released || release
	c.mu.Unlock()
	if release {
		c.a.leave(c.src)
	}
	return err
}

// handOver lifts the deadline of the admission, as the request goes to the go-ocpp server:
// the connection keeps its place until done.
func (c *admitted) handOver() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.handed || c.released {
		return
	}
	c.handed = true
	_ = c.Conn.SetReadDeadline(c.read)
	_ = c.Conn.SetWriteDeadline(c.write)
}

// done gives back the place of a connection handed over, once the go-ocpp server is done
// with it.
func (c *admitted) done() {
	c.mu.Lock()
	release := c.handed && !c.released
	c.released = c.released || release
	c.mu.Unlock()
	if release {
		c.a.leave(c.src)
	}
}

// replaced bounds the end of the session of c, which another connection of its station
// has replaced: if its connection is still open after replacedDrain (a peer that does not
// complete the closing handshake), it is closed, and counted.
func (c *admitted) replaced() {
	time.AfterFunc(replacedDrain, func() {
		c.mu.Lock()
		open := !c.closed && !c.released
		c.mu.Unlock()
		if open {
			_ = c.Conn.Close()
			c.a.cut.Add(1)
		}
	})
}

type admittedKey struct{}

// connContext is the ConnContext of the http.Server: it gives a request its admitted
// connection.
func connContext(ctx context.Context, conn net.Conn) context.Context {
	if tc, ok := conn.(*tls.Conn); ok {
		conn = tc.NetConn()
	}
	if ac, ok := conn.(*admitted); ok {
		return context.WithValue(ctx, admittedKey{}, ac)
	}
	return ctx
}

// admittedOf returns the admitted connection of a request, or nil.
func admittedOf(ctx context.Context) *admitted {
	ac, _ := ctx.Value(admittedKey{}).(*admitted)
	return ac
}
