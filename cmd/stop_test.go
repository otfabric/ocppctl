// SPDX-License-Identifier: MIT

package cmd

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"
)

// stalledOut is a stdout that takes the first write and then holds every write until it is
// opened: a pipe whose reader stopped reading.
type stalledOut struct {
	mu     sync.Mutex
	writes int
	first  chan struct{}
	open   chan struct{}
}

func newStalledOut() *stalledOut {
	return &stalledOut{first: make(chan struct{}), open: make(chan struct{})}
}

func (g *stalledOut) Write(p []byte) (int, error) {
	g.mu.Lock()
	g.writes++
	n := g.writes
	g.mu.Unlock()
	if n == 1 {
		close(g.first)
		return len(p), nil
	}
	<-g.open
	return len(p), nil
}

// Ctrl-C stops `server start` within 10 s also while its stdout takes no events.
func TestStopWithStalledOutput(t *testing.T) {
	g := newStalledOut()
	defer close(g.open)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan int, 1)
	go func() {
		done <- Run(ctx, []string{"server", "start", "--listen", "127.0.0.1:0", "--insecure-transport", "--no-auth",
			"--control-socket", "", "--format", "json"}, strings.NewReader(""), g, &syncBuffer{})
	}()
	select {
	case <-g.first:
	case <-time.After(10 * time.Second):
		t.Fatal("server did not start")
	}
	cancel() // Ctrl-C
	start := time.Now()
	select {
	case <-done:
		if d := time.Since(start); d > 10*time.Second {
			t.Errorf("returned %s after the interrupt", d)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("server start has not returned 15 s after the interrupt while stdout takes no events")
	}
}

// execute handles interrupts around Run.
func TestExecute(t *testing.T) {
	var out, errOut syncBuffer
	if code := execute([]string{"version"}, strings.NewReader(""), &out, &errOut); code != 0 {
		t.Errorf("exit %d: %s", code, errOut.String())
	}
}
