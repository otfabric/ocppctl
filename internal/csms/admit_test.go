// SPDX-License-Identifier: MIT

package csms

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otfabric/go-ocpp"
	"github.com/otfabric/go-ocpp/client"
	"github.com/otfabric/go-ocpp/server"

	"github.com/otfabric/ocppctl/internal/errs"
	"github.com/otfabric/ocppctl/internal/types"
)

// openAfter opens n connections to addr, each sending first (nothing when empty), and
// returns how many of them the server has not closed within wait.
func openAfter(t *testing.T, addr, first string, n int, wait time.Duration) int {
	t.Helper()
	conns := make([]net.Conn, 0, n)
	for range n {
		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
		if first != "" {
			_, _ = io.WriteString(c, first)
		}
		conns = append(conns, c)
	}
	// Each connection is read on its own goroutine: a read whose deadline has already
	// passed reports the timeout without looking at whether the peer has closed.
	deadline := time.Now().Add(wait)
	var open atomic.Int64
	var wg sync.WaitGroup
	for _, c := range conns {
		_ = c.SetReadDeadline(deadline)
		wg.Go(func() {
			if _, err := c.Read(make([]byte, 1)); errors.Is(err, os.ErrDeadlineExceeded) {
				open.Add(1)
			}
		})
	}
	wg.Wait()
	return int(open.Load())
}

// admissionTotal is the --max-stations of the budget tests, and admissionShare the share
// of one source derived from it (an eighth, at least one).
const (
	admissionTotal = 8
	admissionShare = 2
)

func tlsConfig(t *testing.T) StartConfig {
	t.Helper()
	p := newPKI(t, "CS3")
	cfg := plainConfig()
	cfg.InsecureTransport = false
	cfg.TLSCert, cfg.TLSKey = p.serverCert, p.serverKey
	return cfg
}

func countRefused(evs []types.ServerEvent, reason string) int {
	n := 0
	for _, e := range refusedEvents(evs) {
		if strings.Contains(e.Reason, reason) {
			n++
		}
	}
	return n
}

// One source has at most its share of connections open that have not completed their TLS
// handshake, or their request headers; the others are closed at once and reported.
func TestAdmissionBudget(t *testing.T) {
	for name, tc := range map[string]struct {
		cfg   func(*testing.T) StartConfig
		first string
	}{
		"TLS handshake":   {cfg: tlsConfig},
		"request headers": {cfg: func(*testing.T) StartConfig { return plainConfig() }, first: "GET /CS1 HTTP/1.1\r\nHost: x\r\n"},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := tc.cfg(t)
			cfg.MaxStations = admissionTotal
			out := newHeldOutput(nil)
			s := serveWith(t, cfg, out, io.Discard)
			if open := openAfter(t, s.addr, tc.first, admissionTotal+1, 2*time.Second); open > admissionShare {
				t.Errorf("%d of %d connections of one source still open after 2 s; want at most %d", open, admissionTotal+1, admissionShare)
			}
			out.waitFor(t, "refused events", func(evs []types.ServerEvent) bool {
				return countRefused(evs, "too many connections (connection closed at accept)") == admissionTotal+1-admissionShare
			})
		})
	}
}

// The budget of TLS handshakes is the one of go-ocpp's own server.Serve with WithTLS and
// the same limit.
func TestAdmissionBudgetAsGoOCPP(t *testing.T) {
	p := newPKI(t, "CS3")
	pair, err := tls.LoadX509KeyPair(p.serverCert, p.serverKey)
	if err != nil {
		t.Fatal(err)
	}
	discard := func(context.Context, string, types.ServerEvent) {}
	srv, err := server.New(server.WithHandler(ocpp.V16, dispatcher{a: newAnswerer(Default(), discard), v: ocpp.V16}),
		server.WithoutAuthentication(), server.WithMaxStations(admissionTotal),
		server.WithTLS(&tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{pair}}))
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = srv.Close()
		if err := <-served; err != nil {
			t.Logf("Serve: %v", err)
		}
	})
	if open := openAfter(t, ln.Addr().String(), "", admissionTotal+1, 2*time.Second); open > admissionShare {
		t.Errorf("go-ocpp: %d of %d connections still open after 2 s; want at most %d", open, admissionTotal+1, admissionShare)
	}
}

// An address --allow refuses is closed at accept: the server sends nothing, no TLS
// handshake included, and reports it.
func TestAllowAtAccept(t *testing.T) {
	for name, cfg := range map[string]func(*testing.T) StartConfig{
		"TLS":    tlsConfig,
		"no TLS": func(*testing.T) StartConfig { return plainConfig() },
	} {
		t.Run(name, func(t *testing.T) {
			cfg := cfg(t)
			cfg.Allow = []string{"192.0.2.0/24"}
			out := newHeldOutput(nil)
			s := serveWith(t, cfg, out, io.Discard)
			c, err := net.Dial("tcp", s.addr)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = c.Close() }()
			_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
			if n, err := c.Read(make([]byte, 1)); n != 0 || !errors.Is(err, io.EOF) {
				t.Errorf("read: %d bytes, %v; want the connection closed", n, err)
			}
			out.waitFor(t, "refused event", func(evs []types.ServerEvent) bool {
				r := refusedEvents(evs)
				return len(r) == 1 && r[0].Reason == "address not allowed (connection closed at accept)" && r[0].Remote == c.LocalAddr().String()
			})
		})
	}
}

// One deadline runs from accept to the hand-over to go-ocpp: request headers that come a
// few bytes at a time do not move it, with or without TLS.
func TestAdmissionDeadlineFromAccept(t *testing.T) {
	old := admissionTimeout
	admissionTimeout = time.Second
	t.Cleanup(func() { admissionTimeout = old })
	for name, cfg := range map[string]func(*testing.T) StartConfig{
		"TLS":    tlsConfig,
		"no TLS": func(*testing.T) StartConfig { return plainConfig() },
	} {
		t.Run(name, func(t *testing.T) {
			cfg := cfg(t)
			s := serveWith(t, cfg, newHeldOutput(nil), io.Discard)
			accepted := time.Now()
			raw, err := net.Dial("tcp", s.addr)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = raw.Close() }()
			c := raw
			if cfg.TLSCert != "" {
				tc := tls.Client(raw, &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12}) //nolint:gosec // test peer
				if err := tc.Handshake(); err != nil {
					t.Fatal(err)
				}
				c = tc
			}
			closed := make(chan time.Time, 1)
			go func() {
				_, _ = c.Read(make([]byte, 1))
				closed <- time.Now()
			}()
			_, _ = io.WriteString(c, "GET /CS1 HTTP/1.1\r\nHost: x\r\n")
			tick := time.NewTicker(100 * time.Millisecond)
			defer tick.Stop()
			for {
				select {
				case at := <-closed:
					if d := at.Sub(accepted); d > 1600*time.Millisecond {
						t.Errorf("closed %s after accept; want about 1 s", d)
					}
					return
				case <-tick.C:
					if time.Since(accepted) > 3*time.Second {
						t.Fatal("still open 3 s after accept")
					}
					_, _ = io.WriteString(c, "X: y\r\n")
				}
			}
		})
	}
}

// sourced is a listener whose connections come from the remote addresses next gives, in
// the order they are accepted; it sends each connection it accepts to conns.
type sourced struct {
	net.Listener
	next  chan string
	conns chan *fromConn
}

type fakeAddr string

func (a fakeAddr) Network() string { return "tcp" }
func (a fakeAddr) String() string  { return string(a) }

// fromConn is an accepted connection from remote. It records the TCP keep-alive set on it,
// and once stalled, a write waits for its write deadline: a peer that has gone silent
// with data on its way to it.
type fromConn struct {
	net.Conn
	remote net.Addr

	mu        sync.Mutex
	keepAlive *net.KeepAliveConfig
	stalled   bool
	writeBy   time.Time
}

func (c *fromConn) RemoteAddr() net.Addr { return c.remote }

func (c *fromConn) SetKeepAliveConfig(k net.KeepAliveConfig) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.keepAlive = &k
	return nil
}

func (c *fromConn) SetDeadline(t time.Time) error {
	if err := c.SetReadDeadline(t); err != nil {
		return err
	}
	return c.SetWriteDeadline(t)
}

func (c *fromConn) SetWriteDeadline(t time.Time) error {
	c.mu.Lock()
	c.writeBy = t
	c.mu.Unlock()
	return c.Conn.SetWriteDeadline(t)
}

func (c *fromConn) stall() {
	c.mu.Lock()
	c.stalled = true
	c.mu.Unlock()
}

func (c *fromConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	stalled, by := c.stalled, c.writeBy
	c.mu.Unlock()
	if !stalled {
		return c.Conn.Write(p)
	}
	if by.IsZero() {
		select {} // no deadline: the write never ends
	}
	time.Sleep(time.Until(by))
	return 0, os.ErrDeadlineExceeded
}

func (l *sourced) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	fc := &fromConn{Conn: c, remote: fakeAddr(<-l.next)}
	select {
	case l.conns <- fc:
	default:
	}
	return fc, nil
}

// withSources makes Run's listener give its connections the remote addresses sent to the
// channel returned, one per connection, before it is dialled.
func withSources(t *testing.T) chan string {
	t.Helper()
	next, _ := withSourcesAndConns(t)
	return next
}

// withSourcesAndConns is withSources, and returns the accepted connections too.
func withSourcesAndConns(t *testing.T) (chan string, chan *fromConn) {
	t.Helper()
	next, conns := make(chan string, 64), make(chan *fromConn, 64)
	old := listen
	listen = func(network, addr string) (net.Listener, error) {
		ln, err := old(network, addr)
		if err != nil {
			return nil, err
		}
		return &sourced{Listener: ln, next: next, conns: conns}, nil
	}
	t.Cleanup(func() { listen = old })
	return next, conns
}

// station connects identity id from remote and tells whether it was admitted; a connection
// closed at accept is not admitted, a refusal in HTTP fails the test.
func station(t *testing.T, s *served, next chan string, remote, id string, opts ...client.Option) bool {
	t.Helper()
	next <- remote
	_, err := dial(t, "ws://"+s.addr+"/"+id, ocpp.V16, opts...)
	if err == nil {
		return true
	}
	if he, ok := errors.AsType[*client.HandshakeError](err); ok {
		t.Fatalf("%s from %s: HTTP %d", id, remote, he.StatusCode)
	}
	return false
}

// stalled opens a connection from remote that sends nothing and tells whether the server
// keeps it open for 300 ms.
func stalled(t *testing.T, s *served, next chan string, remote string) bool {
	t.Helper()
	next <- remote
	c, err := net.Dial("tcp", s.addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	_ = c.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	_, err = c.Read(make([]byte, 1))
	return errors.Is(err, os.ErrDeadlineExceeded)
}

// A source has its share of the connections, from accept to the end of the session: past
// it, a connection of the source is closed at accept, and one of another source is
// admitted. Sources are IPv4 addresses (4in6 ones too), IPv6 /64 prefixes, and one
// source for what is not an IP address.
func TestSharePerSource(t *testing.T) {
	for name, tc := range map[string]struct {
		same  [3]string // the third is past the share of 2
		other string
	}{
		"IPv4":       {same: [3]string{"192.0.2.1:1000", "192.0.2.1:1001", "192.0.2.1:1002"}, other: "192.0.2.2:1000"},
		"4in6":       {same: [3]string{"[::ffff:192.0.2.1]:1", "192.0.2.1:2", "[::ffff:192.0.2.1]:3"}, other: "192.0.2.9:1"},
		"IPv6 /64":   {same: [3]string{"[2001:db8::1]:1", "[2001:db8::2%eth0]:1", "[2001:db8::3]:1"}, other: "[2001:db8:0:1::1]:1"},
		"no address": {same: [3]string{"pipe", "@", ""}, other: "192.0.2.1:1"},
	} {
		for _, mode := range []string{"sessions", "not yet authenticated"} {
			t.Run(name+"/"+mode, func(t *testing.T) {
				next := withSources(t)
				cfg := plainConfig()
				cfg.MaxStations, cfg.MaxStationsPerSource = 16, 2
				out := newHeldOutput(nil)
				s := serveWith(t, cfg, out, io.Discard)
				admit := func(remote, id string) bool {
					if mode == "sessions" {
						return station(t, s, next, remote, id)
					}
					return stalled(t, s, next, remote)
				}
				for i, remote := range tc.same[:2] {
					if !admit(remote, fmt.Sprintf("CS%d", i)) {
						t.Fatalf("%q not admitted", remote)
					}
				}
				if admit(tc.same[2], "CS2") {
					t.Errorf("%q admitted past the share of its source", tc.same[2])
				}
				if !admit(tc.other, "CS3") {
					t.Errorf("%q of another source not admitted", tc.other)
				}
				out.waitFor(t, "refused event", func(evs []types.ServerEvent) bool {
					r := refusedEvents(evs)
					return len(r) == 1 && r[0].Remote == tc.same[2] && strings.Contains(r[0].Reason, "too many connections")
				})
			})
		}
	}
}

// Authentication changes nothing to the share: authenticated stations hold it, and
// requests of unknown identities hold it until their connection is closed.
func TestShareWithAuthentication(t *testing.T) {
	next := withSources(t)
	cfg := plainConfig()
	cfg.NoAuth = false
	cfg.PasswordsFile = writeFile(t, "pw", "CS1:one\nCS2:two\nCS3:three\n")
	cfg.MaxStations, cfg.MaxStationsPerSource = 16, 2
	out := newHeldOutput(nil)
	s := serveWith(t, cfg, out, io.Discard)
	const a = "192.0.2.1:1"

	// Unknown identities are refused in HTTP; their connections hold the share until they
	// are closed (net/http waits a moment after the answer), and then give it back.
	refusedHTTP, closedAtAccept := 0, 0
	for refusedHTTP < 4 {
		next <- a
		_, err := dial(t, "ws://"+s.addr+"/CSX", ocpp.V16, client.WithBasicAuth("CSX", "x"))
		he, ok := errors.AsType[*client.HandshakeError](err)
		switch {
		case ok && he.StatusCode == 404:
			refusedHTTP++
		case ok || err == nil:
			t.Fatalf("unknown identity: %v", err)
		default:
			closedAtAccept++
		}
	}
	out.waitFor(t, "unknown identities refused", func(evs []types.ServerEvent) bool {
		return countRefused(evs, "unknown station identity") == 4 && countRefused(evs, "too many connections") == closedAtAccept
	})
	admittedSoon := func(remote, id, pw string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for !station(t, s, next, remote, id, client.WithBasicAuth(id, pw)) {
			if time.Now().After(deadline) {
				t.Fatalf("%s from %s not admitted", id, remote)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	admittedSoon(a, "CS1", "one")
	admittedSoon(a, "CS2", "two")
	if station(t, s, next, a, "CS3", client.WithBasicAuth("CS3", "three")) {
		t.Error("an authenticated station admitted past the share of its source")
	}
	admittedSoon("192.0.2.2:1", "CS3", "three")
}

// A station that connects again from another source replaces its session there: the new
// connection takes its place in the share of its own source, and the old one gives its
// place back once its session has ended.
func TestShareOfReplacement(t *testing.T) {
	next := withSources(t)
	cfg := plainConfig()
	cfg.MaxStations, cfg.MaxStationsPerSource = 16, 2
	out := newHeldOutput(nil)
	s := serveWith(t, cfg, out, io.Discard)
	const a, b = "192.0.2.1:1", "192.0.2.2:1"
	if !station(t, s, next, a, "CS1") || !station(t, s, next, b, "CS1") {
		t.Fatal("CS1 not admitted")
	}
	out.waitFor(t, "CS1 replaced", func(evs []types.ServerEvent) bool {
		for _, e := range evs {
			if e.Event == "disconnected" && e.Remote == a {
				return true
			}
		}
		return false
	})
	deadline := time.Now().Add(5 * time.Second)
	for !station(t, s, next, a, "CS2") {
		if time.Now().After(deadline) {
			t.Fatal("the source of the replaced session did not get its place back")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !station(t, s, next, a, "CS3") {
		t.Error("the second place of the replaced session's source not given back")
	}
	if !station(t, s, next, b, "CS4") {
		t.Error("the second place of the replacement's source not admitted")
	}
	if station(t, s, next, b, "CS5") {
		t.Error("the replacement does not count in the share of its source")
	}
}

// --max-stations-per-source at small totals: the total and the share each close a
// connection at accept.
func TestShareSmallTotals(t *testing.T) {
	const a, b, c = "192.0.2.1:1", "192.0.2.2:1", "192.0.2.3:1"
	for name, tc := range map[string]struct {
		total, share int
		admits       [][2]string // remote, "yes" or "no", in order
	}{
		"total 1":           {total: 1, admits: [][2]string{{a, "yes"}, {a, "no"}, {b, "no"}}},
		"total 1, share 1":  {total: 1, share: 1, admits: [][2]string{{a, "yes"}, {b, "no"}}},
		"total 2":           {total: 2, admits: [][2]string{{a, "yes"}, {a, "no"}, {b, "yes"}, {c, "no"}}},
		"total 3":           {total: 3, admits: [][2]string{{a, "yes"}, {a, "yes"}, {a, "no"}, {b, "yes"}, {c, "no"}}},
		"total 7":           {total: 7, admits: [][2]string{{a, "yes"}, {a, "yes"}, {a, "no"}, {b, "yes"}}},
		"total 3, share 1":  {total: 3, share: 1, admits: [][2]string{{a, "yes"}, {a, "no"}, {b, "yes"}, {c, "yes"}, {c, "no"}}},
		"total 16, share 4": {total: 16, share: 4, admits: [][2]string{{a, "yes"}, {a, "yes"}, {a, "yes"}, {a, "yes"}, {a, "no"}, {b, "yes"}}},
		"no address, share": {total: 3, share: 2, admits: [][2]string{{"pipe", "yes"}, {"", "yes"}, {"@", "no"}, {b, "yes"}}},
	} {
		t.Run(name, func(t *testing.T) {
			next := withSources(t)
			cfg := plainConfig()
			cfg.MaxStations, cfg.MaxStationsPerSource = tc.total, tc.share
			s := serveWith(t, cfg, newHeldOutput(nil), io.Discard)
			for i, ad := range tc.admits {
				if got := station(t, s, next, ad[0], fmt.Sprintf("CS%d", i)); got != (ad[1] == "yes") {
					t.Errorf("connection %d from %q: admitted %v", i, ad[0], got)
				}
			}
		})
	}
}

// --max-stations-per-source is below --max-stations, or 1 when that is 1; 0 is the default.
func TestMaxStationsPerSource(t *testing.T) {
	for _, tc := range []struct {
		total, share int
		want         int // 0: refused
	}{
		{0, 0, 1250}, {1, 0, 1}, {2, 0, 1}, {3, 0, 2}, {7, 0, 2}, {16, 0, 2}, {24, 0, 3}, {1024, 0, 128},
		{1, 1, 1}, {2, 1, 1}, {3, 1, 1}, {3, 2, 2},
		{1, 2, 0}, {2, 2, 0}, {3, 3, 0}, {3, 4, 0}, {3, -1, 0},
	} {
		cfg := plainConfig()
		cfg.ControlSocket = ""
		cfg.MaxStations, cfg.MaxStationsPerSource = tc.total, tc.share
		p, err := cfg.plan()
		switch {
		case tc.want == 0 && err == nil:
			t.Errorf("total %d, share %d: accepted", tc.total, tc.share)
		case tc.want == 0:
			if ie, ok := errors.AsType[*errs.Error](err); !ok || ie.Kind != errs.KindInvalidInput {
				t.Errorf("total %d, share %d: %v", tc.total, tc.share, err)
			}
		case err != nil:
			t.Errorf("total %d, share %d: %v", tc.total, tc.share, err)
		case p.share != tc.want:
			t.Errorf("total %d, share %d: share %d, want %d", tc.total, tc.share, p.share, tc.want)
		}
	}
}

// A connection handed to go-ocpp keeps its place while its session ends, its connection
// closed already: here the session's disconnected event waits for the output.
func TestPlaceKeptUntilSessionEnds(t *testing.T) {
	withBudgets(t, budgets[classRefused], budgets[classAuth], budget{events: 8, bytes: 1 << 20})
	next := withSources(t)
	cfg := plainConfig()
	cfg.MaxStations, cfg.MaxStationsPerSource = 16, 2
	out := newHeldOutput(func(e types.ServerEvent) bool { return e.Event == "connected" && e.Identity == "CS1" })
	s := serveWith(t, cfg, out, io.Discard)
	const a = "192.0.2.1:1"
	next <- a
	c1, err := dial(t, "ws://"+s.addr+"/CS1", ocpp.V16)
	if err != nil {
		t.Fatal(err)
	}
	out.waitHeld(t)
	if !station(t, s, next, a, "CS2") { // its connected event fills the source's share of the output
		t.Fatal("CS2 not admitted")
	}
	_ = c1.Close()
	// CS1's connection is closed; its disconnected event waits, and with it its session.
	time.Sleep(300 * time.Millisecond)
	if station(t, s, next, a, "CS3") {
		t.Error("a place given back before the session ended")
	}
	close(out.release)
	out.waitFor(t, "CS1 disconnected", func(evs []types.ServerEvent) bool {
		for _, e := range evs {
			if e.Event == "disconnected" && e.Identity == "CS1" {
				return true
			}
		}
		return false
	})
	deadline := time.Now().Add(5 * time.Second)
	for !station(t, s, next, a, "CS4") {
		if time.Now().After(deadline) {
			t.Fatal("the place not given back once the session ended")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// script is a listener whose Accept returns what the test sends it.
type script struct {
	results chan accepted
	closed  chan struct{}
	once    sync.Once
}

func newScript() *script {
	return &script{results: make(chan accepted), closed: make(chan struct{})}
}

func (l *script) Accept() (net.Conn, error) {
	select {
	case r := <-l.results:
		return r.conn, r.err
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *script) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *script) Addr() net.Addr { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)} }

func anyAllowed(string) bool   { return true }
func noRefusal(_, _, _ string) {}

func testTLS(t *testing.T) *tls.Config {
	t.Helper()
	p := newPKI(t, "CS3")
	pair, err := tls.LoadX509KeyPair(p.serverCert, p.serverKey)
	if err != nil {
		t.Fatal(err)
	}
	return &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{pair}}
}

func (a *admission) counted() (int, map[string]int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	m := map[string]int{}
	for k, v := range a.bySource {
		m[k] = v
	}
	return a.count, m
}

// The place of a connection is given back once: at its close when it was not handed over,
// and otherwise when go-ocpp is done with it, also when it was closed before.
func TestAdmissionReleasePoint(t *testing.T) {
	l := newScript()
	a := newAdmission(l, nil, 4, 2, anyAllowed, noRefusal, nil, nil)
	defer func() { _ = a.Close() }()
	take := func() *admitted {
		t.Helper()
		p1, p2 := net.Pipe()
		t.Cleanup(func() { _ = p2.Close() })
		l.results <- accepted{conn: &fromConn{Conn: p1, remote: fakeAddr("192.0.2.1:1")}}
		c, err := a.Accept()
		if err != nil {
			t.Fatal(err)
		}
		return c.(*admitted)
	}
	want := func(n int) {
		t.Helper()
		if got, by := a.counted(); got != n || by["192.0.2.1"] != n {
			t.Fatalf("counted %d %v, want %d", got, by, n)
		}
	}

	refused := take()
	want(1)
	refused.done() // not handed over: nothing to give back here
	want(1)
	_ = refused.Close()
	want(0)
	_ = refused.Close()
	refused.handOver() // closed: nothing to hand over
	refused.done()
	want(0)

	session := take()
	session.handOver()
	session.handOver()
	_ = session.Close() // the connection closes while go-ocpp still ends the session
	want(1)
	session.done()
	want(0)
	session.done()
	_ = session.Close()
	want(0)
}

// Until it is handed over, a connection's deadlines do not reach past its admission's;
// once handed over, the ones asked for apply.
func TestAdmittedDeadlines(t *testing.T) {
	p1, p2 := net.Pipe()
	defer func() { _ = p2.Close() }()
	ac := &admitted{Conn: p1, a: &admission{bySource: map[string]int{"": 1}, count: 1}, deadline: time.Now().Add(200 * time.Millisecond)}
	if err := ac.SetDeadline(time.Time{}); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if _, err := ac.Read(make([]byte, 1)); !errors.Is(err, os.ErrDeadlineExceeded) || time.Since(start) > 2*time.Second {
		t.Fatalf("read before the hand-over: %v after %s", err, time.Since(start))
	}
	if err := ac.SetDeadline(time.Now().Add(50 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	ac.handOver()
	if _, err := ac.Read(make([]byte, 1)); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("read after the hand-over: %v", err)
	}
	if err := ac.SetDeadline(time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	go func() { _, _ = p2.Write([]byte("x")) }()
	if _, err := ac.Read(make([]byte, 1)); err != nil {
		t.Fatalf("read past the admission's deadline once handed over: %v", err)
	}
	_ = ac.Close()
	if err := ac.SetDeadline(time.Now()); err == nil {
		t.Error("SetDeadline of a closed connection: no error")
	}
}

// An error of the listener reaches the http.Server, and accepting goes on after it; an
// error found when the listener is closed is not handed over.
func TestAdmissionListenerErrors(t *testing.T) {
	l := newScript()
	a := newAdmission(l, testTLS(t), admissionTotal, admissionShare, anyAllowed, noRefusal, nil, nil)
	failed := errors.New("too many open files")
	l.results <- accepted{err: failed}
	if _, err := a.Accept(); !errors.Is(err, failed) {
		t.Fatalf("Accept: %v; want %v", err, failed)
	}
	l.results <- accepted{err: failed} // accepting went on
	a.cancel()                         // as Close does first: no one takes the error now
	returnsSoon(t, "accept", func() { <-a.accepting })
	if err := a.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
	if err := a.Close(); err != nil {
		t.Errorf("second Close: %v", err)
	}
	if _, err := a.Accept(); !errors.Is(err, net.ErrClosed) {
		t.Errorf("Accept after Close: %v", err)
	}
	if a.Addr().String() != l.Addr().String() {
		t.Errorf("Addr: %v", a.Addr())
	}

	// The listener closed under the admission: the error is handed over and accepting ends.
	l = newScript()
	a = newAdmission(l, nil, admissionTotal, admissionShare, anyAllowed, noRefusal, nil, nil)
	_ = l.Close()
	if _, err := a.Accept(); !errors.Is(err, net.ErrClosed) {
		t.Errorf("Accept of a closed listener: %v", err)
	}
	returnsSoon(t, "accept", func() { <-a.accepting })
	_ = a.Close()

	// A connection admitted while no one accepts, the listener then closed: it is closed
	// and gives its place back.
	l = newScript()
	a = newAdmission(l, nil, admissionTotal, admissionShare, anyAllowed, noRefusal, nil, nil)
	p1, p2 := net.Pipe()
	defer func() { _ = p2.Close() }()
	l.results <- accepted{conn: p1}
	_ = a.Close()
	if n, _ := a.counted(); n != 0 {
		t.Errorf("%d connections counted after Close", n)
	}
	if _, err := p2.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Errorf("the connection not closed: %v", err)
	}
}

// A handshake that completes while the listener closes, its connection not taken, is
// closed; a failed handshake is logged with --debug and gives its place back.
func TestAdmissionHandshakeEnds(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var logged lockedBuffer
	a := newAdmission(ln, testTLS(t), admissionTotal, admissionTotal-1, anyAllowed, noRefusal, log.New(&logged, "", 0), nil)
	defer func() { _ = a.Close() }()

	// Not TLS: the handshake fails and is logged.
	bad, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = bad.Close() }()
	_, _ = bad.Write([]byte("GET / HTTP/1.1\r\n\r\n"))
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(logged.String(), "TLS handshake error from "+bad.LocalAddr().String()) {
		if time.Now().After(deadline) {
			t.Fatalf("not logged: %q", logged.String())
		}
		time.Sleep(5 * time.Millisecond)
	}

	// A completed handshake no one accepts: closing the listener closes it. With TLS 1.2
	// the server's Finished comes last, so the server has completed it when the client
	// has; the pause lets HandshakeContext return.
	raw, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	good := tls.Client(raw, &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12, MaxVersion: tls.VersionTLS12}) //nolint:gosec // test peer
	defer func() { _ = good.Close() }()
	_ = good.SetDeadline(time.Now().Add(5 * time.Second))
	if err := good.Handshake(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := good.Read(make([]byte, 1)); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Errorf("read after Close: %v; want the connection closed", err)
	}
	deadline = time.Now().Add(5 * time.Second)
	for {
		n, _ := a.counted()
		if n == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d connections still counted", n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// The log of failed handshakes holds maxQueuedHandshakeLogs lines; past them, lines are
// counted and the count logged.
func TestAdmissionLogOverflow(t *testing.T) {
	var logged bytes.Buffer
	ctx, cancel := context.WithCancel(context.Background())
	a := &admission{debug: log.New(&logged, "", 0), logs: make(chan string, 1), ctx: ctx}
	a.logFailed("first")
	a.logFailed("second")
	a.logFailed("third")
	done := make(chan struct{})
	go func() {
		defer close(done)
		a.log()
	}()
	deadline := time.Now().Add(5 * time.Second)
	for a.overflow.Load() != 0 || len(a.logs) != 0 {
		if time.Now().After(deadline) {
			t.Fatal("not logged")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done
	if got, want := logged.String(), "first\n2 more failed TLS handshakes not logged\n"; got != want {
		t.Errorf("log: %q; want %q", got, want)
	}
	(&admission{}).logFailed("not logged without --debug")
}

// An --allow that is given but names no address is refused: it does not mean any address.
// pflag makes `--allow ,` two empty entries and `--allow ' '` one blank entry, and
// OCPPCTL_ALLOW=, gives the same; `--allow ""` gives none, and the command says it was
// given.
func TestAllowNamesNoAddress(t *testing.T) {
	for name, tc := range map[string]struct {
		allow []string
		given bool
	}{
		"comma": {allow: []string{"", ""}},
		"blank": {allow: []string{" "}},
		"empty": {given: true},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := plainConfig()
			cfg.ControlSocket = ""
			cfg.Allow, cfg.AllowGiven = tc.allow, tc.given
			err := Check(&cfg)
			if ie, ok := errors.AsType[*errs.Error](err); !ok || ie.Kind != errs.KindInvalidInput {
				t.Errorf("Check: %v; want invalid input", err)
			}
		})
	}
}

// A connection that admission did not count gives a request no admitted connection.
func TestConnContextOfOtherConnection(t *testing.T) {
	p1, p2 := net.Pipe()
	defer func() { _ = p1.Close(); _ = p2.Close() }()
	if ac := admittedOf(connContext(context.Background(), p1)); ac != nil {
		t.Errorf("admitted connection %v", ac)
	}
	if ac := admittedOf(connContext(context.Background(), tls.Server(p1, &tls.Config{}))); ac != nil { //nolint:gosec // never used
		t.Errorf("admitted connection %v", ac)
	}
}

// waitAdmitted connects id from remote until it is admitted, and fails past within.
func waitAdmitted(t *testing.T, s *served, next chan string, remote, id string, within time.Duration) time.Duration {
	t.Helper()
	start := time.Now()
	for !station(t, s, next, remote, id) {
		if time.Since(start) > within {
			t.Fatalf("%s from %s not admitted within %s", id, remote, within)
		}
		time.Sleep(20 * time.Millisecond)
	}
	return time.Since(start)
}

// A station that connects again from the address of its open session: with three
// stations or more, the default share has room for it, and it replaces its session; with
// two, it is admitted once its previous connection is detected closed (here the keep-alive
// is simulated by closing it), within the release bound.
func TestReplacementFromTheSameSource(t *testing.T) {
	const a = "192.0.2.1:1"
	t.Run("total 3", func(t *testing.T) {
		next := withSources(t)
		cfg := plainConfig()
		cfg.MaxStations = 3
		out := newHeldOutput(nil)
		s := serveWith(t, cfg, out, io.Discard)
		if !station(t, s, next, a, "CS1") {
			t.Fatal("CS1 not admitted")
		}
		if !station(t, s, next, a, "CS1") {
			t.Fatal("the reconnect from the same address not admitted")
		}
		out.waitFor(t, "the old session replaced", func(evs []types.ServerEvent) bool {
			for _, e := range evs {
				if e.Event == "disconnected" && strings.Contains(e.Reason, "replaced") {
					return true
				}
			}
			return false
		})
	})
	t.Run("total 2", func(t *testing.T) {
		next, conns := withSourcesAndConns(t)
		cfg := plainConfig()
		cfg.MaxStations = 2
		s := serveWith(t, cfg, newHeldOutput(nil), io.Discard)
		if !station(t, s, next, a, "CS1") {
			t.Fatal("CS1 not admitted")
		}
		old := <-conns
		if station(t, s, next, a, "CS1") {
			t.Fatal("a second connection of the address admitted at a share of 1")
		}
		<-conns
		_ = old.Close() // detected closed
		if d := waitAdmitted(t, s, next, a, "CS1", replacedDrain); d > replacedDrain {
			t.Errorf("admitted %s after the detection", d)
		}
	})
}

// Each accepted connection gets the TCP keep-alive that bounds the detection of a peer
// gone silent.
func TestAcceptedKeepAlive(t *testing.T) {
	next, conns := withSourcesAndConns(t)
	s := serveWith(t, plainConfig(), newHeldOutput(nil), io.Discard)
	if !station(t, s, next, "192.0.2.1:1", "CS1") {
		t.Fatal("CS1 not admitted")
	}
	c := <-conns
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.keepAlive == nil || *c.keepAlive != keepAlive {
		t.Fatalf("keep-alive %+v, want %+v", c.keepAlive, keepAlive)
	}
	if b := keepAlive.Idle + time.Duration(keepAlive.Count)*keepAlive.Interval; !keepAlive.Enable || b > 30*time.Second {
		t.Errorf("detection bound %s", b)
	}
}

// partialKeepAlive is a connection of a platform that cannot set every keep-alive value:
// it refuses a configuration that refuses says so for, and records the others.
type partialKeepAlive struct {
	net.Conn
	refuses func(net.KeepAliveConfig) bool
	set     []net.KeepAliveConfig
}

func (c *partialKeepAlive) SetKeepAliveConfig(k net.KeepAliveConfig) error {
	if c.refuses(k) {
		return errors.New("not supported")
	}
	c.set = append(c.set, k)
	return nil
}

// Where the platform cannot set every keep-alive value, the others are set, or keep-alive
// is enabled with the platform's own values, and one warning says so.
func TestKeepAliveInPart(t *testing.T) {
	for name, tc := range map[string]struct {
		refuses func(net.KeepAliveConfig) bool
		want    net.KeepAliveConfig
	}{
		"no count": {func(k net.KeepAliveConfig) bool { return k.Count > 0 },
			net.KeepAliveConfig{Enable: true, Idle: keepAlive.Idle, Interval: keepAlive.Interval, Count: -1}},
		"no value": {func(k net.KeepAliveConfig) bool { return k.Idle > 0 || k.Interval > 0 || k.Count > 0 },
			net.KeepAliveConfig{Enable: true, Idle: -1, Interval: -1, Count: -1}},
	} {
		t.Run(name, func(t *testing.T) {
			warned := make(chan string, 2)
			a := &admission{warn: func(msg string) { warned <- msg }}
			for range 2 {
				c := &partialKeepAlive{refuses: tc.refuses}
				a.setKeepAlive(c)
				if len(c.set) != 1 || c.set[0] != tc.want {
					t.Errorf("keep-alive set %+v, want %+v", c.set, tc.want)
				}
			}
			if msg := <-warned; !strings.Contains(msg, "--ping-interval") {
				t.Errorf("warning %q", msg)
			}
			(&admission{}).setKeepAlive(&partialKeepAlive{refuses: tc.refuses}) // no output: no warning
			if len(warned) != 0 {
				t.Errorf("a second warning: %q", <-warned)
			}
		})
	}
}

// A session whose peer has gone silent while the server writes to it is closed at
// writeBound, and its place given back.
func TestSilentPeerWithDataInFlight(t *testing.T) {
	old := writeBound
	writeBound = 500 * time.Millisecond
	t.Cleanup(func() { writeBound = old })
	next, conns := withSourcesAndConns(t)
	cfg := plainConfig()
	cfg.MaxStations = 2 // a share of 1
	cfg.PingInterval = "100ms"
	out := newHeldOutput(nil)
	s := serveWith(t, cfg, out, io.Discard)
	const a = "192.0.2.1:1"
	if !station(t, s, next, a, "CS1") {
		t.Fatal("CS1 not admitted")
	}
	(<-conns).stall() // the next ping is not written
	stalled := time.Now()
	out.waitFor(t, "CS1 disconnected", func(evs []types.ServerEvent) bool {
		for _, e := range evs {
			if e.Event == "disconnected" {
				return true
			}
		}
		return false
	})
	waitAdmitted(t, s, next, a, "CS2", 5*time.Second)
	if d := time.Since(stalled); d > writeBound+replacedDrain+time.Second {
		t.Errorf("admitted %s after the peer went silent", d)
	}
}

// A replaced session whose peer does not complete the closing handshake is closed at
// replacedDrain, and its place given back, well before go-ocpp's bound of the closing
// handshake.
func TestReplacedSessionDrainBounded(t *testing.T) {
	old := replacedDrain
	replacedDrain = 300 * time.Millisecond
	t.Cleanup(func() { replacedDrain = old })
	next := withSources(t)
	cfg := plainConfig()
	cfg.MaxStations, cfg.MaxStationsPerSource = 16, 1
	out := newHeldOutput(nil)
	var stderr lockedBuffer
	s := serveWith(t, cfg, out, &stderr)
	const a, b = "192.0.2.1:1", "192.0.2.2:1"
	next <- a
	silent, err := net.Dial("tcp", s.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = silent.Close() }()
	_, _ = io.WriteString(silent, "GET /CS1 HTTP/1.1\r\nHost: x\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n"+
		"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Protocol: ocpp1.6\r\n\r\n")
	_ = silent.SetReadDeadline(time.Now().Add(5 * time.Second))
	if line, err := bufio.NewReader(silent).ReadString('\n'); err != nil || !strings.Contains(line, "101") {
		t.Fatalf("upgrade: %q %v", line, err)
	}
	out.waitFor(t, "CS1 connected", func(evs []types.ServerEvent) bool {
		for _, e := range evs {
			if e.Event == "connected" {
				return true
			}
		}
		return false
	})
	if !station(t, s, next, b, "CS1") { // replaces the silent session
		t.Fatal("the replacement not admitted")
	}
	replaced := time.Now()
	waitAdmitted(t, s, next, a, "CS2", 5*time.Second)
	if d := time.Since(replaced); d > replacedDrain+2*time.Second {
		t.Errorf("the replaced session's place given back %s after the replacement", d)
	}
	s.stop(t, 15*time.Second)
	if !strings.Contains(stderr.String(), "1 replaced sessions did not end within 300ms") {
		t.Errorf("stderr: %q", stderr.String())
	}
}

// While a replaced session's handler waits (its disconnected event, for the output), its
// connection keeps its place: the source does not go past its share.
func TestReplacedSessionWaitingKeepsItsPlace(t *testing.T) {
	old := replacedDrain
	replacedDrain = 100 * time.Millisecond
	t.Cleanup(func() { replacedDrain = old })
	withBudgets(t, budgets[classRefused], budgets[classAuth], budget{events: 8, bytes: 1 << 20})
	next := withSources(t)
	cfg := plainConfig()
	cfg.MaxStations, cfg.MaxStationsPerSource = 16, 2
	out := newHeldOutput(func(e types.ServerEvent) bool { return e.Event == "connected" })
	s := serveWith(t, cfg, out, io.Discard)
	const a = "192.0.2.1:1"
	if !station(t, s, next, a, "CS1") {
		t.Fatal("CS1 not admitted")
	}
	out.waitHeld(t)
	// The replacement's connected event fills the source's share of the output; the old
	// session's disconnected event waits for it.
	if !station(t, s, next, a, "CS1") {
		t.Fatal("the replacement not admitted")
	}
	time.Sleep(3 * replacedDrain)
	if station(t, s, next, a, "CS2") {
		t.Error("the source went past its share while the replaced session's handler waits")
	}
	close(out.release)
	waitAdmitted(t, s, next, a, "CS3", 5*time.Second)
}

// A connection that offers no supported subprotocol is upgraded and closed by go-ocpp,
// and gives its place back.
func TestUnsupportedSubprotocolGivesItsPlaceBack(t *testing.T) {
	next := withSources(t)
	cfg := plainConfig()
	cfg.MaxStations = 2 // a share of 1
	s := serveWith(t, cfg, newHeldOutput(nil), io.Discard)
	const a = "192.0.2.1:1"
	next <- a
	c, err := net.Dial("tcp", s.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	_, _ = io.WriteString(c, "GET /CS1 HTTP/1.1\r\nHost: x\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n"+
		"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Protocol: ocpp0.1\r\n\r\n")
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	if line, err := bufio.NewReader(c).ReadString('\n'); err != nil || !strings.Contains(line, "101") {
		t.Fatalf("upgrade: %q %v", line, err)
	}
	_ = c.Close()
	waitAdmitted(t, s, next, a, "CS1", 3*time.Second)
}
