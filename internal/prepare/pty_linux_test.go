package prepare

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/sdougbrown/paddock/internal/engine/podman"
	"github.com/sdougbrown/paddock/internal/resolve"
	"golang.org/x/sys/unix"
)

func testPreparedWorkerResize(t *testing.T, b Builder, e *podman.Engine, r *resolve.Resolution) {
	t.Helper()
	fd, err := unix.Open("/dev/ptmx", unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	master := os.NewFile(uintptr(fd), "pty master")
	defer master.Close()
	if err := unix.IoctlSetPointerInt(fd, unix.TIOCSPTLCK, 0); err != nil {
		t.Fatal(err)
	}
	n, err := unix.IoctlGetInt(fd, unix.TIOCGPTN)
	if err != nil {
		t.Fatal(err)
	}
	slave, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", n), os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer slave.Close()
	resize := func(rows, cols uint16) {
		t.Helper()
		if err := unix.IoctlSetWinsize(fd, unix.TIOCSWINSZ, &unix.Winsize{Row: rows, Col: cols}); err != nil {
			t.Fatal(err)
		}
	}
	resize(24, 80)
	e.Stdin, e.Stdout, e.Stderr = slave, slave, slave
	r.Argv = []string{"/usr/bin/python3", "-u", "-c", `
import os, signal, subprocess

def observe(*_):
    cols, rows = os.get_terminal_size(0)
    if (rows, cols) == (39, 117):
        print(f"resize-observed:{rows} {cols}")
        raise SystemExit(37)

signal.signal(signal.SIGWINCH, observe)
print("resize-ready:" + subprocess.check_output(["fixture"], text=True).strip())
while True:
    signal.pause()
`}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	var code int
	var runErr error
	go func() {
		defer close(done)
		code, runErr = b.Run(ctx, r)
	}()
	defer func() { cancel(); <-done }()

	out := bufio.NewReader(master)
	readUntil := func(want string) {
		t.Helper()
		if err := master.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
			t.Fatal(err)
		}
		var transcript strings.Builder
		for {
			line, err := out.ReadString('\n')
			transcript.WriteString(line)
			if strings.TrimSpace(line) == want {
				return
			}
			if err != nil {
				t.Fatalf("waiting for %q on prepared PTY: %v, got %q", want, err, transcript.String())
			}
		}
	}
	readUntil("resize-ready:fixture-1.2.3")
	resize(39, 117)
	// The test is not the PTY's controlling process. Deliver the signal
	// the kernel sends the foreground group on an actual terminal resize.
	if err := syscall.Kill(os.Getpid(), syscall.SIGWINCH); err != nil {
		t.Fatal(err)
	}
	readUntil("resize-observed:39 117")
	<-done
	if runErr != nil || code != 37 {
		t.Fatalf("resized worker: code %d, err %v", code, runErr)
	}
}
