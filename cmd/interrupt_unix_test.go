// SPDX-License-Identifier: MIT

//go:build unix

package cmd

import (
	"bufio"
	"errors"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
)

const interruptChild = "OCPPCTL_TEST_INTERRUPT_CHILD"

// The process of TestSecondInterrupt: `server start` with a stdout that takes no event
// after the first, which says on stderr when it is listening.
func TestInterruptChild(t *testing.T) {
	if os.Getenv(interruptChild) == "" {
		t.Skip("run by TestSecondInterrupt")
	}
	g := newStalledOut()
	go func() {
		<-g.first
		_, _ = os.Stderr.WriteString("listening\n")
	}()
	os.Exit(execute([]string{"server", "start", "--listen", "127.0.0.1:0", "--insecure-transport", "--no-auth",
		"--control-socket", "", "--format", "json"}, strings.NewReader(""), g, os.Stderr))
}

// A second Ctrl-C ends `server start` at once, while the first one waits for its stdout.
func TestSecondInterrupt(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^TestInterruptChild$")
	cmd.Env = append(os.Environ(), interruptChild+"=1")
	stderr, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	ended := make(chan error, 1)
	listening := make(chan struct{})
	go func() {
		sc := bufio.NewScanner(stderr)
		for sc.Scan() {
			if sc.Text() == "listening" {
				close(listening)
			}
		}
		ended <- cmd.Wait()
	}()
	select {
	case <-listening:
	case <-time.After(10 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("the child did not start")
	}
	_ = cmd.Process.Signal(os.Interrupt)
	time.Sleep(300 * time.Millisecond)
	_ = cmd.Process.Signal(os.Interrupt)
	select {
	case err := <-ended:
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			t.Fatalf("the child ended with %v; want ended by the second interrupt", err)
		}
		if ws, ok := ee.Sys().(syscall.WaitStatus); !ok || !ws.Signaled() || ws.Signal() != syscall.SIGINT {
			t.Errorf("the child ended with %v; want ended by the second interrupt", err)
		}
	case <-time.After(3 * time.Second):
		_ = cmd.Process.Kill()
		if err := <-ended; err == nil {
			t.Log("the child ended normally once killed")
		}
		t.Error("the second interrupt did not end the child")
	}
}
