// SPDX-License-Identifier: MIT

package csms

import (
	"context"
	"fmt"
	"net/netip"
	"strconv"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/otfabric/ocppctl/internal/types"
)

// The event output of `server start`. Events are queued and written by one goroutine, so
// that a request or a callback hands its event over and goes on: it does not wait while
// the output writes the events of other sources. Each class of event has a queue bounded
// in events and in bytes, and each source a share of it.

// class is a class of events; each has a queue and loss counts of its own.
type class int

const (
	// classRefused: the requests the server answers itself before go-ocpp sees them (HTTP
	// 403, 404 and 503). They never wait: past the source's share or the total they are
	// dropped and counted.
	classRefused class = iota
	// classAuth: the refusals of the authenticator (HTTP 401 and 404). They never wait
	// either.
	classAuth
	// classStation: the events of sessions, messages and control-socket CALLs, and the
	// server's own. Past the source's share the event waits for that source's own events
	// to be written; past the total it is dropped and counted.
	classStation
	numClasses
)

var classNames = [numClasses]string{"refused", "authentication", "station"}

// budget bounds a queue in events and in bytes.
type budget struct{ events, bytes int }

// share is one source's part of b: an eighth of it, at least one event and one byte.
func (b budget) share() budget { return budget{events: max(1, b.events/8), bytes: max(1, b.bytes/8)} }

// check refuses a budget in which one source's share is not below the total.
func (b budget) check() error {
	if s := b.share(); s.events >= b.events || s.bytes >= b.bytes {
		return fmt.Errorf("event queue of %d events and %d bytes: a source's share (%d events, %d bytes) must be below it",
			b.events, b.bytes, s.events, s.bytes)
	}
	return nil
}

// budgets are the queues of the classes. A refusal report holds less than 1 KiB (its
// path is cut, maxReasonPath); a station event holds a message of at most go-ocpp's
// 64 KiB, with its answer.
var budgets = [numClasses]budget{
	classRefused: {events: 1024, bytes: 1 << 20},
	classAuth:    {events: 1024, bytes: 1 << 20},
	classStation: {events: 4096, bytes: 64 << 20},
}

// Bounds of the end of Run.
var (
	// outputDrainBound is how long after the start of its stop Run waits for the output to
	// take the events still queued, minDrain at least; with warnBound, it keeps the stop
	// within 10 s.
	outputDrainBound = 9 * time.Second
	minDrain         = 100 * time.Millisecond
	// reportInterval is the least time between two reports of dropped events.
	reportInterval = time.Second
	// maxDropEntries bounds the sources and reasons counted apart in each class; the
	// others are counted together.
	maxDropEntries = 256
)

// localSource is the source of the server's own events (listening, stopping).
const localSource = "local"

// otherSources names, in a report, the drops of the sources past maxDropEntries.
const otherSources = "other"

// sourceOf returns the source a remote address counts against: the IPv4 address, the /64
// prefix of an IPv6 address, or "" for an address that is not one: those share one
// source.
func sourceOf(remote string) string {
	var a netip.Addr
	if ap, err := netip.ParseAddrPort(remote); err == nil {
		a = ap.Addr()
	} else if a, err = netip.ParseAddr(remote); err != nil {
		return ""
	}
	a = a.Unmap().WithZone("")
	if a.Is4() {
		return a.String()
	}
	p, _ := a.Prefix(64)
	return p.String()
}

type queued struct {
	ev   types.ServerEvent
	size int
}

// source is the queue of one source in one class.
type source struct {
	key    string
	events []queued
	bytes  int
	// room, when not nil, is closed once an event of this source has been taken.
	room chan struct{}
}

type queue struct {
	limit, share  budget
	events, bytes int
	sources       map[string]*source
	// turn lists the sources with events, in the order the writer takes them.
	turn []*source
}

type dropKey struct{ source, reason string }

type drops struct {
	n     map[dropKey]int64
	order []dropKey
	other map[string]int64 // by reason
	total int64
}

func (d *drops) add(source, reason string) {
	k := dropKey{source, reason}
	switch _, ok := d.n[k]; {
	case ok:
	case len(d.n) < maxDropEntries:
		d.order = append(d.order, k)
	default:
		d.other[reason]++
		d.total++
		return
	}
	d.n[k]++
	d.total++
}

// output queues events and writes them, one at a time, on its own goroutine.
type output struct {
	write func(types.ServerEvent)

	mu      sync.Mutex
	classes [numClasses]queue
	next    class // the class the writer looks at first
	drops   [numClasses]drops
	// lastReport is when drops were last reported.
	lastReport time.Time
	wake       chan struct{}
	// waitEnd is closed by endWaits: no station event waits for its share any more.
	waitEnd  chan struct{}
	waitDone bool
	// closed: no event is taken any more; the writer writes what is queued and returns.
	closed bool
	// abandoned: Run stopped waiting for the writer, which starts no write any more.
	abandoned bool
	writing   bool
	done      chan struct{}
}

// newOutput returns the output of the events; run is its writer, the only caller of
// write.
func newOutput(write func(types.ServerEvent)) (*output, error) {
	o := &output{write: write, wake: make(chan struct{}, 1), waitEnd: make(chan struct{}), done: make(chan struct{})}
	for cl := range numClasses {
		b := budgets[cl]
		if err := b.check(); err != nil {
			return nil, err
		}
		o.classes[cl] = queue{limit: b, share: b.share(), sources: map[string]*source{}}
		o.drops[cl] = drops{n: map[dropKey]int64{}, other: map[string]int64{}}
	}
	o.lastReport = time.Now()
	return o, nil
}

// eventSize is about what an event takes in memory.
// maxEventField bounds a text field of an event that comes from a peer or its request (an
// identity, an action, a reason, an error): past it, the field is cut, and says so.
const maxEventField = 512

// cutField returns s, or its first maxEventField bytes at most, cut between characters,
// and how long it was.
func cutField(s string) string {
	if len(s) <= maxEventField {
		return s
	}
	n := maxEventField
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "... (cut, " + strconv.Itoa(len(s)) + " bytes)"
}

// boundFields cuts the text fields of e that come from a peer.
func boundFields(e *types.ServerEvent) {
	e.Identity, e.Action, e.Remote = cutField(e.Identity), cutField(e.Action), cutField(e.Remote)
	e.ErrorCode, e.ErrorDescription, e.Reason = cutField(e.ErrorCode), cutField(e.ErrorDescription), cutField(e.Reason)
}

func eventSize(e *types.ServerEvent) int {
	n := 256 + len(e.Time) + len(e.Event) + len(e.Identity) + len(e.Version) + len(e.Remote) + len(e.Address) +
		len(e.ControlSocket) + len(e.SessionID) + len(e.Action) + len(e.Request) + len(e.Response) +
		len(e.ErrorCode) + len(e.ErrorDescription) + len(e.Reason) + len(e.Class) + len(e.Source)
	for _, v := range e.Versions {
		n += len(v)
	}
	return n
}

// offer queues ev of class cl for the source key, or drops it past the source's share or
// the total; reason names it in a loss count.
func (o *output) offer(cl class, key, reason string, ev types.ServerEvent) {
	o.put(context.Background(), false, cl, key, reason, ev)
}

// post queues ev as offer does, but past the source's share it waits until an event of
// that source has been taken by the writer, ctx ends or endWaits is called; in the last
// two cases it is dropped. Past the total it is dropped at once.
func (o *output) post(ctx context.Context, cl class, key, reason string, ev types.ServerEvent) {
	o.put(ctx, true, cl, key, reason, ev)
}

func (o *output) put(ctx context.Context, wait bool, cl class, key, reason string, ev types.ServerEvent) {
	boundFields(&ev)
	size := eventSize(&ev)
	o.mu.Lock()
	defer o.mu.Unlock()
	for {
		if o.closed {
			o.dropLocked(cl, key, reason)
			return
		}
		q := &o.classes[cl]
		s := q.sources[key]
		if s == nil {
			s = &source{key: key}
			q.sources[key] = s
		}
		if len(s.events) == 0 || (len(s.events) < q.share.events && s.bytes+size <= q.share.bytes) {
			if q.events >= q.limit.events || q.bytes+size > q.limit.bytes {
				o.forgetLocked(q, s)
				o.dropLocked(cl, key, reason)
				return
			}
			if len(s.events) == 0 {
				q.turn = append(q.turn, s)
			}
			s.events = append(s.events, queued{ev: ev, size: size})
			s.bytes += size
			q.events++
			q.bytes += size
			o.signal()
			return
		}
		if !wait || o.waitDone {
			o.dropLocked(cl, key, reason)
			return
		}
		if s.room == nil {
			s.room = make(chan struct{})
		}
		room := s.room
		o.mu.Unlock()
		select {
		case <-room:
			o.mu.Lock()
		case <-ctx.Done():
			o.mu.Lock()
			o.dropLocked(cl, key, reason)
			return
		case <-o.waitEnd:
			o.mu.Lock()
			o.dropLocked(cl, key, reason)
			return
		}
	}
}

// forgetLocked removes s from its queue when it holds nothing and nobody waits for it.
func (o *output) forgetLocked(q *queue, s *source) {
	if len(s.events) == 0 && s.room == nil {
		delete(q.sources, s.key)
	}
}

func (o *output) dropLocked(cl class, key, reason string) {
	o.drops[cl].add(key, reason)
	o.signal()
}

func (o *output) signal() {
	select {
	case o.wake <- struct{}{}:
	default:
	}
}

// popLocked takes the next event: the classes in turn, and in each its sources in turn.
func (o *output) popLocked() (types.ServerEvent, bool) {
	for i := range numClasses {
		cl := (o.next + i) % numClasses
		q := &o.classes[cl]
		if len(q.turn) == 0 {
			continue
		}
		o.next = (cl + 1) % numClasses
		s := q.turn[0]
		q.turn = q.turn[1:]
		it := s.events[0]
		s.events[0] = queued{}
		s.events = s.events[1:]
		s.bytes -= it.size
		q.events--
		q.bytes -= it.size
		if len(s.events) > 0 {
			q.turn = append(q.turn, s)
		}
		if s.room != nil {
			close(s.room)
			s.room = nil
		}
		o.forgetLocked(q, s)
		return it.ev, true
	}
	return types.ServerEvent{}, false
}

// reportsLocked returns the reports of the drops counted since the last ones, when they
// are due (or force), and resets the counts.
func (o *output) reportsLocked(force bool) []types.ServerEvent {
	if !o.dropsPendingLocked() || (!force && time.Since(o.lastReport) < reportInterval) {
		return nil
	}
	var out []types.ServerEvent
	report := func(cl class, src, reason string, n int64) {
		ev := types.NewServerEvent("dropped")
		ev.Class, ev.Source, ev.Reason, ev.Dropped = classNames[cl], src, reason, &n
		out = append(out, ev)
	}
	for cl := range numClasses {
		d := &o.drops[cl]
		for _, k := range d.order {
			report(cl, k.source, k.reason, d.n[k])
		}
		for reason, n := range d.other {
			report(cl, otherSources, reason, n)
		}
		o.drops[cl] = drops{n: map[dropKey]int64{}, other: map[string]int64{}}
	}
	o.lastReport = time.Now()
	return out
}

// dropsPendingLocked tells whether drops wait to be reported.
func (o *output) dropsPendingLocked() bool {
	for cl := range numClasses {
		if o.drops[cl].total > 0 {
			return true
		}
	}
	return false
}

func (o *output) run() {
	defer close(o.done)
	o.mu.Lock()
	defer o.mu.Unlock()
	for {
		batch := o.reportsLocked(o.closed)
		if batch == nil {
			if ev, ok := o.popLocked(); ok {
				batch = []types.ServerEvent{ev}
			}
		}
		if batch == nil {
			if o.closed {
				return
			}
			o.sleepLocked()
			continue
		}
		for _, ev := range batch {
			if o.abandoned {
				return
			}
			o.writing = true
			o.mu.Unlock()
			o.write(ev)
			o.mu.Lock()
			o.writing = false
		}
	}
}

// sleepLocked waits for an event or a drop, or until the drops counted are due to be
// reported.
func (o *output) sleepLocked() {
	var due <-chan time.Time
	if o.dropsPendingLocked() {
		t := time.NewTimer(reportInterval - time.Since(o.lastReport))
		defer t.Stop()
		due = t.C
	}
	o.mu.Unlock()
	select {
	case <-o.wake:
	case <-due:
	}
	o.mu.Lock()
}

// endWaits ends the waits of station events for their share: they are dropped.
func (o *output) endWaits() {
	o.mu.Lock()
	defer o.mu.Unlock()
	if !o.waitDone {
		o.waitDone = true
		close(o.waitEnd)
	}
}

// close takes no event any more and waits, at most bound, for the writer to write what is
// queued and the reports of what was dropped. It returns how many events it left
// unwritten (the one being written included) and how many drops it left unreported;
// nothing is written once it has returned but the event whose write was in progress.
func (o *output) close(bound time.Duration) (unwritten, unreported int64) {
	o.endWaits()
	o.mu.Lock()
	o.closed = true
	o.signal()
	o.mu.Unlock()
	t := time.NewTimer(bound)
	defer t.Stop()
	select {
	case <-o.done:
		return 0, 0
	case <-t.C:
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.abandoned = true
	for cl := range numClasses {
		unwritten += int64(o.classes[cl].events)
		unreported += o.drops[cl].total
	}
	if o.writing {
		unwritten++
	}
	return unwritten, unreported
}
