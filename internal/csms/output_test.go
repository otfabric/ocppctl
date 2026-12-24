// SPDX-License-Identifier: MIT

package csms

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/otfabric/go-ocpp"

	"github.com/otfabric/ocppctl/internal/types"
)

// withBudgets sets the event queues for one test.
func withBudgets(t *testing.T, refused, auth, station budget) {
	t.Helper()
	old := budgets
	budgets = [numClasses]budget{classRefused: refused, classAuth: auth, classStation: station}
	t.Cleanup(func() { budgets = old })
}

// setDrainBounds sets outputDrainBound and warnBound for one test.
func setDrainBounds(t *testing.T, drain, warning time.Duration) {
	t.Helper()
	oldDrain, oldWarn := outputDrainBound, warnBound
	outputDrainBound, warnBound = drain, warning
	t.Cleanup(func() { outputDrainBound, warnBound = oldDrain, oldWarn })
}

// droppedReport returns what a dropped event reports.
func droppedReport(e types.ServerEvent) (class, source, reason string, n int64, ok bool) {
	if e.Event != "dropped" || e.Dropped == nil {
		return "", "", "", 0, false
	}
	return e.Class, e.Source, e.Reason, *e.Dropped, true
}

// gate is an output whose writes each wait for a token: the test decides when the writer
// takes the next event.
type gate struct {
	mu      sync.Mutex
	written []types.ServerEvent
	tokens  chan struct{}
	started chan types.ServerEvent
}

func newGate() *gate {
	return &gate{tokens: make(chan struct{}, 1024), started: make(chan types.ServerEvent, 1024)}
}

func (g *gate) write(e types.ServerEvent) {
	g.started <- e
	<-g.tokens
	g.mu.Lock()
	g.written = append(g.written, e)
	g.mu.Unlock()
}

func (g *gate) all() []types.ServerEvent {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]types.ServerEvent(nil), g.written...)
}

// next waits for the writer to start the write of an event.
func (g *gate) next(t *testing.T) types.ServerEvent {
	t.Helper()
	select {
	case e := <-g.started:
		return e
	case <-time.After(5 * time.Second):
		t.Fatal("the writer started no write")
		return types.ServerEvent{}
	}
}

func startOutput(t *testing.T, write func(types.ServerEvent)) *output {
	t.Helper()
	o, err := newOutput(write)
	if err != nil {
		t.Fatal(err)
	}
	go o.run()
	return o
}

func named(name string) types.ServerEvent { return types.ServerEvent{Event: name} }

// returnsSoon fails the test unless f returns within 5 s.
func returnsSoon(t *testing.T, what string, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); f() }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("%s did not return", what)
	}
}

// A source is an IPv4 address or an IPv6 /64 prefix; an address that is neither counts
// against one shared source.
func TestSourceOf(t *testing.T) {
	for remote, want := range map[string]string{
		"10.1.2.3:5000":                 "10.1.2.3",
		"10.1.2.3":                      "10.1.2.3",
		"[::ffff:10.1.2.3]:5000":        "10.1.2.3",
		"[2001:db8:1:2::5]:9":           "2001:db8:1:2::/64",
		"[2001:db8:1:2:ffff:1:2:3]:9":   "2001:db8:1:2::/64",
		"[2001:db8:1:3::5]:9":           "2001:db8:1:3::/64",
		"[fe80::1%en0]:1":               "fe80::/64",
		"2001:db8:1:2:aaaa:bbbb:cccc:1": "2001:db8:1:2::/64",
		"":                              "",
		"@":                             "",
		"pipe":                          "",
	} {
		if got := sourceOf(remote); got != want {
			t.Errorf("sourceOf(%q) = %q, want %q", remote, got, want)
		}
	}
}

// A source's share is an eighth of the queue, at least one event and one byte, and must be
// below the queue's total: a queue of 1 event or 1 byte is refused.
func TestBudgetShareBelowTotal(t *testing.T) {
	for _, tc := range []struct {
		b     budget
		share budget
		ok    bool
	}{
		{budget{1, 1 << 20}, budget{1, 128 << 10}, false},
		{budget{16, 1}, budget{2, 1}, false},
		{budget{2, 2}, budget{1, 1}, true},
		{budget{8, 64}, budget{1, 8}, true},
		{budget{16, 1 << 20}, budget{2, 128 << 10}, true},
		{budget{4096, 64 << 20}, budget{512, 8 << 20}, true},
	} {
		if got := tc.b.share(); got != tc.share {
			t.Errorf("%+v: share %+v, want %+v", tc.b, got, tc.share)
		}
		if err := tc.b.check(); (err == nil) != tc.ok {
			t.Errorf("%+v: check %v, want ok=%t", tc.b, err, tc.ok)
		}
	}
	for cl := range numClasses {
		if err := budgets[cl].check(); err != nil {
			t.Errorf("default budget of %s: %v", classNames[cl], err)
		}
	}
	withBudgets(t, budget{1, 1 << 20}, budget{1024, 1 << 20}, budget{4096, 1 << 20})
	if _, err := newOutput(func(types.ServerEvent) {}); err == nil {
		t.Error("newOutput took a queue of one event")
	}
	cfg := plainConfig()
	cfg.Listen, cfg.ControlSocket = "127.0.0.1:0", ""
	if err := Run(context.Background(), &cfg, func(types.ServerEvent) {}, nil, nil); err == nil {
		t.Error("Run started with a queue of one event")
	}
}

// With a queue of two events, each source has one place: a second event of a source is
// dropped, and so is the event of a third source once the two places are taken. The
// drops are counted per source and per reason.
func TestSmallQueue(t *testing.T) {
	withBudgets(t, budget{2, 1 << 20}, budget{2, 1 << 20}, budget{2, 1 << 20})
	o, err := newOutput(func(types.ServerEvent) {})
	if err != nil {
		t.Fatal(err)
	}
	o.offer(classRefused, "10.0.0.1", "not found", named("refused"))
	o.offer(classRefused, "10.0.0.1", "not found", named("refused"))
	o.offer(classRefused, "10.0.0.2", "not allowed", named("refused"))
	o.offer(classRefused, "10.0.0.3", "not found", named("refused"))
	o.post(context.Background(), classStation, "10.0.0.1", "call_received", named("call_received"))
	q := &o.classes[classRefused]
	if q.events != 2 {
		t.Errorf("%d refusals queued, want 2", q.events)
	}
	d := o.drops[classRefused]
	if d.n[dropKey{"10.0.0.1", "not found"}] != 1 || d.n[dropKey{"10.0.0.3", "not found"}] != 1 || d.total != 2 {
		t.Errorf("drops %+v", d.n)
	}
	if o.classes[classStation].events != 1 || o.drops[classStation].total != 0 {
		t.Error("the station event did not get its own queue")
	}
	// Past its total bytes an event is dropped, also as the first of its source.
	o.post(context.Background(), classStation, "10.0.0.9", "call_received",
		types.ServerEvent{Event: "call_received", Request: json.RawMessage(strings.Repeat("x", 2<<20))})
	if o.drops[classStation].n[dropKey{"10.0.0.9", "call_received"}] != 1 {
		t.Errorf("an event larger than the queue was not dropped: %+v", o.drops[classStation].n)
	}
	if _, ok := o.classes[classStation].sources["10.0.0.9"]; ok {
		t.Error("a source with nothing queued is kept")
	}
}

// Each class has its own queue and loss count: refusals that fill theirs take no room from
// the authenticator's refusals or from the stations' events, and the stations' events take
// none from the refusals.
func TestClassesHaveTheirOwnRoom(t *testing.T) {
	withBudgets(t, budget{16, 1 << 20}, budget{16, 1 << 20}, budget{16, 1 << 20})
	o, err := newOutput(func(types.ServerEvent) {})
	if err != nil {
		t.Fatal(err)
	}
	for i := range 64 {
		o.offer(classRefused, "10.0.0."+string(rune('a'+i%26)), "not found", named("refused"))
		o.offer(classStation, "10.0.1."+string(rune('a'+i%26)), "call_received", named("call_received"))
	}
	if o.classes[classRefused].events != 16 || o.classes[classStation].events != 16 {
		t.Fatalf("queues %d, %d, want both full (16)", o.classes[classRefused].events, o.classes[classStation].events)
	}
	o.offer(classAuth, "10.0.0.a", "no credentials", named("refused"))
	if o.classes[classAuth].events != 1 || o.drops[classAuth].total != 0 {
		t.Error("an authentication refusal found no room")
	}
	if o.drops[classRefused].total != 48 || o.drops[classStation].total != 48 {
		t.Errorf("drops: refused %d, station %d, want 48 each", o.drops[classRefused].total, o.drops[classStation].total)
	}
}

// A station event past its source's share waits for that source's own events only: an
// event of another source is queued at once while it waits, and the wait ends once the
// writer has taken an event of its own source.
func TestStationWaitsForItsOwnSource(t *testing.T) {
	withBudgets(t, budget{16, 1 << 20}, budget{16, 1 << 20}, budget{16, 1 << 20}) // share: 2
	g := newGate()
	o := startOutput(t, g.write)
	t.Cleanup(func() {
		close(g.tokens)
		o.close(time.Second)
	})
	bg := context.Background()
	o.post(bg, classStation, "A", "e", named("a1"))
	if e := g.next(t); e.Event != "a1" {
		t.Fatalf("writing %s, want a1", e.Event)
	}
	o.post(bg, classStation, "A", "e", named("a2"))
	o.post(bg, classStation, "A", "e", named("a3"))
	waited := make(chan struct{})
	go func() {
		defer close(waited)
		o.post(bg, classStation, "A", "e", named("a4"))
	}()
	returnsSoon(t, "an event of another source", func() { o.post(bg, classStation, "B", "e", named("b1")) })
	select {
	case <-waited:
		t.Fatal("A's event past its share did not wait")
	default:
	}
	g.tokens <- struct{}{} // a1 written; the writer takes a2 (A's turn comes first)
	if e := g.next(t); e.Event != "a2" {
		t.Fatalf("writing %s, want a2", e.Event)
	}
	returnsSoon(t, "A's wait", func() { <-waited })
	for range 3 {
		g.tokens <- struct{}{}
		g.next(t)
	}
	g.tokens <- struct{}{}
	returnsSoon(t, "the rest", func() {
		for len(g.all()) < 5 {
			time.Sleep(time.Millisecond)
		}
	})
	var names []string
	for _, e := range g.all() {
		names = append(names, e.Event)
	}
	if got := strings.Join(names, " "); got != "a1 a2 b1 a3 a4" {
		t.Errorf("written %s, want a1 a2 b1 a3 a4 (sources in turn)", got)
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.drops[classStation].total != 0 {
		t.Error("an event was dropped")
	}
}

// A station event waiting for its share is dropped and counted when its context ends, or
// when Run ends the waits.
func TestStationWaitEnds(t *testing.T) {
	withBudgets(t, budget{16, 1 << 20}, budget{16, 1 << 20}, budget{16, 1 << 20})
	o, err := newOutput(func(types.ServerEvent) {}) // no writer: nothing is taken
	if err != nil {
		t.Fatal(err)
	}
	bg := context.Background()
	// waiting waits until an event of key waits for room.
	waiting := func(key string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			o.mu.Lock()
			s := o.classes[classStation].sources[key]
			w := s != nil && s.room != nil
			o.mu.Unlock()
			if w {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("no event of %s waits", key)
			}
			time.Sleep(time.Millisecond)
		}
	}
	o.post(bg, classStation, "A", "e", named("a1"))
	o.post(bg, classStation, "A", "e", named("a2"))
	ctx, cancel := context.WithCancel(bg)
	waited := make(chan struct{})
	go func() {
		defer close(waited)
		o.post(ctx, classStation, "A", "call_received", named("a3"))
	}()
	waiting("A")
	cancel()
	returnsSoon(t, "the wait at the end of its context", func() { <-waited })
	o.post(bg, classStation, "B", "e", named("b1"))
	o.post(bg, classStation, "B", "e", named("b2"))
	waited = make(chan struct{})
	go func() {
		defer close(waited)
		o.post(bg, classStation, "A", "connected", named("a4"))
	}()
	waited2 := make(chan struct{})
	go func() {
		defer close(waited2)
		o.post(bg, classStation, "B", "connected", named("b3"))
	}()
	waiting("B")
	o.endWaits()
	returnsSoon(t, "the wait of B at endWaits", func() { <-waited2 })
	o.endWaits()
	returnsSoon(t, "the wait at endWaits", func() { <-waited })
	o.post(bg, classStation, "A", "disconnected", named("a5")) // no wait once ended
	d := o.drops[classStation]
	for _, r := range []string{"call_received", "connected", "disconnected"} {
		if d.n[dropKey{"A", r}] != 1 {
			t.Errorf("%s not counted as dropped: %+v", r, d.n)
		}
	}
	if d.n[dropKey{"B", "connected"}] != 1 {
		t.Errorf("B's connected not counted as dropped: %+v", d.n)
	}
}

// Drops are reported in "dropped" events, per class, source and reason, at most every
// reportInterval; past maxDropEntries sources and reasons of a class they are counted
// together as "other". After close, an event is dropped without a report.
func TestDropReports(t *testing.T) {
	withBudgets(t, budget{8, 1 << 20}, budget{8, 1 << 20}, budget{8, 1 << 20}) // share: 1
	oldEntries, oldInterval := maxDropEntries, reportInterval
	maxDropEntries, reportInterval = 2, 50*time.Millisecond
	t.Cleanup(func() { maxDropEntries, reportInterval = oldEntries, oldInterval })
	g := newGate()
	o := startOutput(t, g.write)
	o.offer(classRefused, "10.0.0.1", "not found", named("r1"))
	if e := g.next(t); e.Event != "r1" {
		t.Fatalf("writing %s", e.Event)
	}
	// Held at r1: one place per source.
	for range 3 {
		o.offer(classRefused, "10.0.0.1", "not found", named("r"))
		o.offer(classRefused, "2001:db8::/64", "not allowed", named("r"))
	}
	o.offer(classRefused, "10.0.0.3", "not found", named("r"))
	o.offer(classRefused, "10.0.0.3", "not found", named("r"))
	o.offer(classAuth, "", "no credentials", named("a"))
	o.offer(classAuth, "", "no credentials", named("a"))
	close(g.tokens)
	var reports []types.ServerEvent
	deadline := time.After(5 * time.Second)
	for len(reports) < 4 {
		select {
		case e := <-g.started:
			if e.Event == "dropped" {
				reports = append(reports, e)
			}
		case <-deadline:
			t.Fatalf("reports %+v", reports)
		}
	}
	got := map[string]int64{}
	for _, e := range reports {
		got[e.Class+" "+e.Source+" "+e.Reason] = *e.Dropped
	}
	want := map[string]int64{
		"refused 10.0.0.1 not found":        2,
		"refused 2001:db8::/64 not allowed": 2,
		"refused other not found":           1,
		"authentication  no credentials":    1,
	}
	for k, n := range want {
		if got[k] != n {
			t.Errorf("report %q: %d, want %d (all: %v)", k, got[k], n, got)
		}
	}
	if u, r := o.close(5 * time.Second); u != 0 || r != 0 {
		t.Errorf("close: %d unwritten, %d unreported", u, r)
	}
	o.offer(classRefused, "10.0.0.1", "not found", named("late"))
	if o.drops[classRefused].total != 1 {
		t.Error("an event after close was not counted")
	}
}

// close returns at its bound while the output holds a write, and the writer starts no
// write after that.
func TestCloseBoundedWhileWriteHeld(t *testing.T) {
	g := newGate()
	o := startOutput(t, g.write)
	o.offer(classStation, localSource, "listening", named("listening"))
	g.next(t)
	o.offer(classStation, localSource, "stopping", named("stopping"))
	o.offer(classStation, "10.0.0.1", "connected", named("connected"))
	start := time.Now()
	u, r := o.close(100 * time.Millisecond)
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("close took %v", d)
	}
	if u != 3 || r != 0 {
		t.Errorf("close: %d unwritten, %d unreported; want 3, 0", u, r)
	}
	close(g.tokens)
	returnsSoon(t, "the writer", func() { <-o.done })
	if n := len(g.all()); n != 1 {
		t.Errorf("%d writes, want only the one in progress", n)
	}
}

// fakePeer is a peer of the server with a remote address, or none.
type fakePeer struct{ remote string }

type peerWithAddr struct{ fakePeer }

func (p peerWithAddr) RemoteAddr() string                       { return p.remote }
func (p fakePeer) ID() string                                   { return "CS" }
func (p fakePeer) Version() ocpp.Version                        { return ocpp.V16 }
func (p fakePeer) Call(context.Context, string, any, any) error { return nil }

// The dispatcher of a station whose share is full waits; the dispatcher of a station
// from another source answers meanwhile. A peer without a remote address counts against
// the shared source.
func TestDispatcherWaitsForItsOwnSource(t *testing.T) {
	withBudgets(t, budget{16, 1 << 20}, budget{16, 1 << 20}, budget{16, 1 << 20}) // share: 2
	g := newGate()
	o := startOutput(t, g.write)
	t.Cleanup(func() {
		close(g.tokens)
		o.close(time.Second)
	})
	c := &CSMS{out: o}
	d := dispatcher{a: newAnswerer(Default(), c.stationEvent), v: ocpp.V16}
	a := peerWithAddr{fakePeer{remote: "10.0.0.1:1000"}}
	bg := context.Background()
	if _, err := d.Dispatch(bg, a, "Heartbeat", json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	g.next(t) // held at A's call_received; A's answered is queued
	answered := make(chan struct{})
	go func() {
		defer close(answered)
		_, _ = d.Dispatch(bg, a, "Heartbeat", json.RawMessage(`{}`))
	}()
	returnsSoon(t, "the dispatcher of another source", func() {
		_, err := d.Dispatch(bg, peerWithAddr{fakePeer{remote: "10.0.0.2:1000"}}, "Heartbeat", json.RawMessage(`{}`))
		if err != nil {
			t.Error(err)
		}
	})
	returnsSoon(t, "a SEND of a peer without address", func() {
		_ = d.DispatchSend(bg, fakePeer{}, "NotifyPeriodicEventStream", json.RawMessage(`{}`))
	})
	o.mu.Lock()
	_, shared := o.classes[classStation].sources[""]
	o.mu.Unlock()
	if !shared {
		t.Error("the peer without address is not the shared source")
	}
	select {
	case <-answered:
		t.Fatal("A's dispatcher past its share did not wait")
	default:
	}
	g.tokens <- struct{}{}
	returnsSoon(t, "A's dispatcher", func() { <-answered })
}
