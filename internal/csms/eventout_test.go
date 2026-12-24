// SPDX-License-Identifier: MIT

package csms

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/otfabric/go-ocpp"
	"github.com/otfabric/go-ocpp/client"

	"github.com/otfabric/ocppctl/internal/types"
)

// heldOutput records the events of a server; the first event hold accepts is not taken
// until release is closed.
type heldOutput struct {
	hold    func(types.ServerEvent) bool
	held    chan struct{}
	release chan struct{}
	once    sync.Once

	mu       sync.Mutex
	got      []types.ServerEvent
	returned bool // Run has returned
	late     int  // writes started after Run returned
}

func newHeldOutput(hold func(types.ServerEvent) bool) *heldOutput {
	return &heldOutput{hold: hold, held: make(chan struct{}), release: make(chan struct{})}
}

func (h *heldOutput) emit(e types.ServerEvent) {
	h.mu.Lock()
	if h.returned {
		h.late++
	}
	h.mu.Unlock()
	if h.hold != nil && h.hold(e) {
		first := false
		h.once.Do(func() { first = true })
		if first {
			close(h.held)
			<-h.release
		}
	}
	h.mu.Lock()
	h.got = append(h.got, e)
	h.mu.Unlock()
}

func (h *heldOutput) all() []types.ServerEvent {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]types.ServerEvent(nil), h.got...)
}

// waitFor waits until match accepts the events so far.
func (h *heldOutput) waitFor(t *testing.T, what string, match func([]types.ServerEvent) bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !match(h.all()) {
		if time.Now().After(deadline) {
			t.Fatalf("%s: not within 10 s; events %d", what, len(h.all()))
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (h *heldOutput) waitHeld(t *testing.T) {
	t.Helper()
	select {
	case <-h.held:
	case <-time.After(10 * time.Second):
		t.Fatal("the output was not held")
	}
}

// served is a server of a test with its own output.
type served struct {
	addr   string
	cancel context.CancelFunc
	done   chan error
}

func serveWith(t *testing.T, cfg StartConfig, out *heldOutput, stderr io.Writer) *served {
	t.Helper()
	cfg.Listen, cfg.ControlSocket = "127.0.0.1:0", ""
	ctx, cancel := context.WithCancel(context.Background())
	s := &served{cancel: cancel, done: make(chan error, 1)}
	ready := make(chan net.Addr, 1)
	go func() {
		err := Run(ctx, &cfg, out.emit, stderr, func(a net.Addr) { ready <- a })
		out.mu.Lock()
		out.returned = true
		out.mu.Unlock()
		s.done <- err
	}()
	select {
	case a := <-ready:
		s.addr = a.String()
	case err := <-s.done:
		cancel()
		t.Fatalf("Run: %v", err)
	case <-time.After(10 * time.Second):
		cancel()
		t.Fatal("the server did not start")
	}
	t.Cleanup(func() {
		cancel()
		select {
		case <-out.release:
		default:
			close(out.release)
		}
		select {
		case err := <-s.done:
			_ = err // what Run returns after the cancel is not what these tests check
		case <-time.After(30 * time.Second):
		}
	})
	return s
}

// stop ends the server and returns how long Run took to return.
func (s *served) stop(t *testing.T, bound time.Duration) time.Duration {
	t.Helper()
	start := time.Now()
	s.cancel()
	select {
	case err := <-s.done:
		if err != nil {
			t.Errorf("Run: %v", err)
		}
		s.done <- nil
	case <-time.After(bound):
		t.Fatalf("Run did not return within %v of the end of its context", bound)
	}
	return time.Since(start)
}

// refusedRequest sends a GET for path on a new connection and returns the status of the answer
// and the connection, read to its end within 3 s: whether the server closed it. A
// connection closed without an answer (at accept) has status 0.
func refusedRequest(t *testing.T, addr, path string) (status int, closed bool) {
	t.Helper()
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := io.WriteString(c, "GET "+path+" HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
		return 0, true
	}
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, nil)
	if errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("no answer to a request: %v", err)
	}
	if err != nil {
		return 0, true
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	_, err = br.ReadByte()
	return resp.StatusCode, err == io.EOF
}

func refusedEvents(evs []types.ServerEvent) []types.ServerEvent {
	var out []types.ServerEvent
	for _, e := range evs {
		if e.Event == "refused" {
			out = append(out, e)
		}
	}
	return out
}

// The path a refused event repeats is cut to a bound that does not depend on the request,
// and says so.
func TestRefusedEventPathBounded(t *testing.T) {
	out := newHeldOutput(nil)
	s := serveWith(t, plainConfig(), out, io.Discard)
	long := "/a/" + strings.Repeat("x", 900<<10)
	if status, _ := refusedRequest(t, s.addr, long); status != http.StatusNotFound {
		t.Fatalf("HTTP %d, want 404", status)
	}
	if status, _ := refusedRequest(t, s.addr, "/a/b"); status != http.StatusNotFound {
		t.Fatalf("HTTP %d, want 404", status)
	}
	out.waitFor(t, "two refused events", func(evs []types.ServerEvent) bool { return len(refusedEvents(evs)) == 2 })
	refused := refusedEvents(out.all())
	if r := refused[0].Reason; len(r) > 512 || !strings.Contains(r, "(cut, 921603 bytes)") {
		t.Errorf("reason of %d bytes, want at most 512 and marked as cut: %.120q", len(r), r)
	}
	if r := refused[1].Reason; r != "path /a/b is not /<identity> (HTTP 404)" {
		t.Errorf("reason %.120q", r)
	}
}

// A station is answered while the output holds the report of another request's refusal.
func TestStationAnsweredWhileRefusalReportHeld(t *testing.T) {
	out := newHeldOutput(func(e types.ServerEvent) bool { return e.Event == "refused" })
	s := serveWith(t, plainConfig(), out, io.Discard)
	c := mustDial(t, "ws://"+s.addr+"/B", ocpp.V16)
	go func() { _, _ = refusedRequest(t, s.addr, "/a/b") }()
	out.waitHeld(t)
	heartbeat(t, c)
	close(out.release)
}

// While the output holds a refusal report, refused requests are answered and their
// connections closed at once, whether the peer is outside --allow or allowed and asking
// for wrong paths; no goroutine stays behind, a station is still answered, and the
// reports past the source's share are counted and reported once the output moves.
func TestRefusalsWhileOutputHeld(t *testing.T) {
	for name, tc := range map[string]struct {
		allow  []string
		path   string
		status int
		reason string
	}{
		"outside allow": {allow: []string{"10.0.0.0/8"}, path: "/a/" + strings.Repeat("y", 64<<10), status: 0, reason: "not allowed"},
		"allowed peer":  {allow: []string{"127.0.0.0/8", "::1"}, path: "/a/" + strings.Repeat("y", 64<<10), status: http.StatusNotFound, reason: "not found"},
		"wrong paths":   {path: "/x/y", status: http.StatusNotFound, reason: "not found"},
	} {
		t.Run(name, func(t *testing.T) {
			out := newHeldOutput(func(e types.ServerEvent) bool { return e.Event == "refused" })
			s := serveWith(t, func() StartConfig { c := plainConfig(); c.Allow = tc.allow; return c }(), out, io.Discard)
			var station *client.Client
			if tc.status == http.StatusNotFound {
				station = mustDial(t, "ws://"+s.addr+"/B", ocpp.V16)
			}
			if status, _ := refusedRequest(t, s.addr, tc.path); status != tc.status {
				t.Fatalf("HTTP %d, want %d", status, tc.status)
			}
			out.waitHeld(t)
			base := runtime.NumGoroutine()
			const n = 200
			for i := range n {
				status, closed := refusedRequest(t, s.addr, tc.path)
				if status != tc.status || !closed {
					t.Fatalf("request %d: HTTP %d, closed %t; want %d, closed", i, status, closed, tc.status)
				}
			}
			if station != nil {
				heartbeat(t, station)
			}
			deadline := time.Now().Add(5 * time.Second)
			for runtime.NumGoroutine() > base+2 && time.Now().Before(deadline) {
				time.Sleep(10 * time.Millisecond)
			}
			if g := runtime.NumGoroutine(); g > base+2 {
				t.Errorf("%d goroutines, %d before the requests", g, base)
			}
			close(out.release)
			var dropped int64
			out.waitFor(t, "the report of the dropped refusals", func(evs []types.ServerEvent) bool {
				dropped = 0
				for _, e := range evs {
					if class, src, reason, k, ok := droppedReport(e); ok && class == "refused" && src == "127.0.0.1" && reason == tc.reason {
						dropped += k
					}
				}
				return dropped > 0 && int64(len(refusedEvents(evs)))+dropped == n+1
			})
		})
	}
}

// heartbeat sends a Heartbeat that must be answered within 3 s.
func heartbeat(t *testing.T, c *client.Client) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var resp map[string]any
	if err := c.Call(ctx, "Heartbeat", map[string]any{}, &resp); err != nil {
		t.Errorf("station: %v", err)
	}
}

// lockedBuffer is a bytes.Buffer safe for concurrent use.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

// blockedWriter holds every write until release is closed.
type blockedWriter struct{ release chan struct{} }

func (w blockedWriter) Write(p []byte) (int, error) { <-w.release; return len(p), nil }

// Run returns within a fixed bound once its context ends, also while the output holds a
// write: the events it could not write are counted on stderr, and no write starts after
// it has returned. The count is not waited for past its own bound when stderr is held
// too.
func TestRunReturnsWhileOutputHeld(t *testing.T) {
	setDrainBounds(t, 200*time.Millisecond, 200*time.Millisecond)
	held := blockedWriter{release: make(chan struct{})}
	t.Cleanup(func() { close(held.release) })
	for name, stderr := range map[string]io.Writer{"stderr": &lockedBuffer{}, "no stderr": nil, "stderr held": held} {
		t.Run(name, func(t *testing.T) {
			out := newHeldOutput(func(e types.ServerEvent) bool { return e.Event == "listening" })
			s := serveWith(t, plainConfig(), out, stderr)
			out.waitHeld(t)
			s.stop(t, 10*time.Second)
			if b, ok := stderr.(*lockedBuffer); ok && !strings.Contains(b.String(), "the output did not take 2 events") {
				t.Errorf("stderr %q, want the count of the events not written", b.String())
			}
			close(out.release)
			time.Sleep(100 * time.Millisecond)
			out.mu.Lock()
			defer out.mu.Unlock()
			if out.late > 0 {
				t.Errorf("%d writes started after Run returned", out.late)
			}
			if len(out.got) != 1 {
				t.Errorf("%d events written, want the one in progress", len(out.got))
			}
		})
	}
}

// One request makes an event of a few KiB at most, whatever its request line: a path of
// 256 KiB of bytes outside ASCII (three bytes each once percent-encoded) is cut.
func TestRefusedEventSize(t *testing.T) {
	for name, allow := range map[string][]string{
		"wrong path":    nil,
		"outside allow": {"10.9.9.9"},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := plainConfig()
			cfg.Allow = allow
			out := newHeldOutput(nil)
			s := serveWith(t, cfg, out, io.Discard)
			const n = 256 << 10
			path := "/a/" + strings.Repeat("\xff", n)
			_, _ = refusedRequest(t, s.addr, path)
			out.waitFor(t, "a refused event", func(evs []types.ServerEvent) bool { return len(refusedEvents(evs)) == 1 })
			ev := refusedEvents(out.all())[0]
			b, err := json.Marshal(ev)
			if err != nil {
				t.Fatal(err)
			}
			if len(b) > 4<<10 {
				t.Errorf("a %d-byte event from a %d-byte path", len(b), len(path))
			}
		})
	}
}

// The identity of a station, which OCPP 1.6 does not bound, and the other fields that
// come from a peer, are cut in the events.
func TestEventFieldsBounded(t *testing.T) {
	long := strings.Repeat("\xffI", 8<<10)
	t.Run("connected", func(t *testing.T) {
		out := newHeldOutput(nil)
		s := serveWith(t, plainConfig(), out, io.Discard)
		mustDial(t, "ws://"+s.addr+"/"+url.PathEscape(long), ocpp.V16)
		out.waitFor(t, "connected", func(evs []types.ServerEvent) bool {
			for _, e := range evs {
				if e.Event == "connected" {
					return true
				}
			}
			return false
		})
		for _, e := range out.all() {
			if e.Event == "connected" && (len(e.Identity) > maxEventField+64 || !strings.HasSuffix(e.Identity, "(cut, 16384 bytes)")) {
				t.Errorf("identity of %d bytes: %.80q", len(e.Identity), e.Identity)
			}
		}
	})
	t.Run("unknown identity", func(t *testing.T) {
		cfg := plainConfig()
		cfg.NoAuth, cfg.PasswordsFile = false, writeFile(t, "pw", "CS1:one\n")
		out := newHeldOutput(nil)
		s := serveWith(t, cfg, out, io.Discard)
		_, _ = dial(t, "ws://"+s.addr+"/"+url.PathEscape(long), ocpp.V16, client.WithBasicAuth(long, "y"))
		out.waitFor(t, "refused", func(evs []types.ServerEvent) bool { return len(refusedEvents(evs)) == 1 })
		if e := refusedEvents(out.all())[0]; len(e.Identity) > maxEventField+64 || !strings.HasSuffix(e.Identity, "(cut, 16384 bytes)") {
			t.Errorf("identity of %d bytes: %.80q", len(e.Identity), e.Identity)
		}
	})
	t.Run("cut between characters", func(t *testing.T) {
		s := strings.Repeat("a", maxEventField-1) + "é" + "b"
		if got := cutField(s); !strings.HasPrefix(got, strings.Repeat("a", maxEventField-1)+"...") {
			t.Errorf("cut: %q", got[maxEventField-4:])
		}
	})
}
