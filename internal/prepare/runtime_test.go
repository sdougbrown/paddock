package prepare

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/sdougbrown/paddock/internal/engine"
	"github.com/sdougbrown/paddock/internal/engine/podman"
	"github.com/sdougbrown/paddock/internal/plan"
	"github.com/sdougbrown/paddock/internal/runstage"
	"golang.org/x/sys/unix"
)

// The controller, watchdog, and start client are separate processes. Each
// barrier releases on a process event, never on elapsed startup time.
func TestLeasedRuntimeHandoff(t *testing.T) {
	for _, tc := range []struct {
		name, fault string
		kept        bool
	}{
		{"no start before ACK", "before", false},
		{"refused claim cleans staging before collection", "refused", false},
		{"lost ACK cleans claimed staging cooperatively", "lost-ack", false},
		{"lost ACK retains staging without absence", "lost-ack-unknown", true},
		{"cancel after ACK before start", "ack-cancel", false},
		{"controller dies before ACK", "before-death", false},
		{"start fails after ACK", "start-failure", false},
		{"cancel during late start", "cancel", false},
		{"cancel reaps a stuck client without proof", "stuck", true},
		{"controller dies during late start", "during", false},
		{"controller dies after startup", "after", false},
		{"watchdog dies after ACK", "watchdog", true},
		{"ambiguous teardown", "ambiguous", true},
		{"normal exit preserves status and output", "normal", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if runtime.GOOS != "linux" || os.Geteuid() == 0 {
				t.Skip("leased runtime requires a non-root Linux caller")
			}
			s := Store{Home: t.TempDir()}
			g, l, err := s.Ensure(t.Context(), toolKey("runtime"), false, "podman", produce("tool"))
			if err != nil {
				t.Fatal(err)
			}
			if tc.fault == "refused" {
				if err = l.Abort(); err != nil {
					t.Fatal(err)
				}
				_, l, err = s.Acquire("other-engine", toolKey("runtime"))
				if err != nil {
					t.Fatal(err)
				}
			}
			stage, err := l.Stage()
			if err != nil {
				t.Fatal(err)
			}
			put(t, filepath.Join(stage, "keep"), "staging", 0600)
			// Keep the socket path short for sockaddr_un.
			dir, err := os.MkdirTemp("", "paddock-handoff-")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { os.RemoveAll(dir) })
			ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Join(dir, "socket"), Net: "unix"})
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			bin := filepath.Join(dir, "podman")
			put(t, bin, "#!/bin/sh\nexec \"$LEASE_TEST_EXE\" lease-fake \"$@\"\n", 0700)
			out, childOut, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer out.Close()
			defer childOut.Close()
			cmd := exec.CommandContext(t.Context(), os.Args[0], "lease-controller")
			cmd.Env = append(os.Environ(), "LEASE_TEST_EXE="+os.Args[0], "LEASE_TEST_DIR="+dir,
				"LEASE_TEST_HOME="+s.Home, "LEASE_TEST_RUNTIME="+l.Runtime(), "LEASE_TEST_FAULT="+tc.fault, "GORACE=atexit_sleep_ms=0")
			cmd.Stdout, cmd.Stderr = childOut, childOut
			if err = cmd.Start(); err != nil {
				t.Fatal(err)
			}
			childOut.Close()
			defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
			next := func(want string) (*net.UnixConn, int) {
				t.Helper()
				ln.SetDeadline(time.Now().Add(8 * time.Second))
				c, err := ln.AcceptUnix()
				if err != nil {
					t.Fatalf("waiting for %s: %v", want, err)
				}
				t.Cleanup(func() { c.Close() })
				c.SetReadDeadline(time.Now().Add(8 * time.Second))
				var got string
				var pid int
				if _, err = fmt.Fscan(c, &got, &pid); err != nil || got != want {
					t.Fatalf("event = %s %d (%v), want %s", got, pid, err, want)
				}
				return c, pid
			}
			goAhead := func(c net.Conn) {
				t.Helper()
				if _, err := fmt.Fprintln(c, "proceed"); err != nil {
					t.Fatal(err)
				}
			}
			drop := func() {
				t.Helper()
				if err := cmd.Process.Kill(); err != nil {
					t.Fatal(err)
				}
			}
			gate, wd := next("watchdog")
			watchdog, err := os.FindProcess(wd)
			if err != nil {
				t.Fatal(err)
			}
			defer watchdog.Release()
			if tc.fault == "before-death" {
				drop()
				_ = cmd.Wait() // the controller's start pipe is now closed
			}
			if tc.fault == "before" {
				gate.Close() // lost watchdog before durable ACK
			} else {
				goAhead(gate)
			}
			if strings.HasPrefix(tc.fault, "lost-ack") {
				claimed, _ := next("claim-before-ack")
				goAhead(claimed)
			}
			if tc.fault != "before" && tc.fault != "before-death" && tc.fault != "start-failure" && tc.fault != "refused" && tc.fault != "ack-cancel" && !strings.HasPrefix(tc.fault, "lost-ack") {
				client, _ := next("run")
				if tc.fault == "cancel" || tc.fault == "stuck" {
					if err := cmd.Process.Signal(syscall.SIGUSR1); err != nil {
						t.Fatal(err)
					}
				}
				if tc.fault == "during" {
					drop()
				}
				if tc.fault == "cancel" || tc.fault == "during" || tc.fault == "stuck" {
					stop, _ := next("stop-missing")
					stop.Close()
				}
				if tc.fault != "stuck" {
					goAhead(client) // runtime appears after the first unsuccessful stop
					created, _ := next("created")
					created.Close()
				}
				switch tc.fault {
				case "stuck": // leave the exact start client blocked in its gate
				case "watchdog":
					if err := watchdog.Kill(); err != nil {
						t.Fatal(err)
					}
				case "after", "cancel", "during":
					if tc.fault == "after" {
						drop()
					}
					stopped, _ := next("stop-found")
					stopped.Close()
					goAhead(client)
				default:
					goAhead(client)
				}
			}
			out.SetReadDeadline(time.Now().Add(10 * time.Second))
			body, err := io.ReadAll(out) // EOF also waits for the detached watchdog
			if err != nil {
				t.Fatalf("watchdog/control/stdio did not settle: %v, output %q", err, body)
			}
			if err := cmd.Wait(); tc.fault == "ack-cancel" && err != nil {
				t.Fatalf("ACK cancellation fixture: %v (output %q)", err, body)
			}
			if tc.fault == "normal" && string(body) != "client stdout\nclient stderr\ncode=42 err=false\n" {
				t.Fatalf("status/streams: %q", body)
			}
			if (tc.fault == "before" || tc.fault == "ambiguous" || tc.fault == "watchdog" || tc.fault == "cancel" || tc.fault == "stuck") && !strings.Contains(string(body), "err=true") {
				t.Fatalf("controller did not surface failure: %q", body)
			}
			if tc.fault == "start-failure" && string(body) != "code=125 err=false\n" {
				t.Fatalf("did not propagate failed start status: %q", body)
			}
			calls, _ := os.ReadFile(filepath.Join(dir, "calls"))
			if tc.fault == "refused" || tc.fault == "ack-cancel" || strings.HasPrefix(tc.fault, "lost-ack") {
				want := ""
				if tc.fault != "refused" {
					want = "rm\nexists\n"
				}
				if string(calls) != want {
					t.Fatalf("early handoff backend calls: got %q, want %q", calls, want)
				}
				_, err := os.Stat(runstage.RunDirectories(stage, l.Runtime()).State)
				if tc.kept && err != nil || !tc.kept && !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("early run staging before collection: %v", err)
				}
			}
			if strings.HasPrefix(tc.fault, "before") && strings.Contains(string(calls), "run\n") {
				t.Fatalf("client started without ACK: %s", calls)
			}
			if tc.fault == "watchdog" && strings.Contains(string(calls), "exists\n") {
				t.Fatalf("controller fabricated post-ACK proof: %s", calls)
			}
			if tc.fault == "stuck" && (!strings.HasSuffix(string(calls), "rm\nexists\n") || strings.Contains(string(calls), "client-exit\n")) {
				t.Fatalf("a stuck start client was not reaped before final teardown: %s", calls)
			}
			if tc.fault == "normal" || tc.fault == "during" || tc.fault == "cancel" || tc.fault == "after" {
				if !strings.HasSuffix(string(calls), "client-exit\nrm\nexists\n") || strings.Count(string(calls), "rm\nexists\n") != 1 {
					t.Fatalf("final teardown was missing or before settlement: %s", calls)
				}
			}
			if _, err = s.Collect(t.Context()); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{stage, g.Host} {
				_, err := os.Stat(name)
				wantKept := tc.kept || tc.fault == "before-death" // no live controller to close unarmed pending
				if wantKept && err != nil || !wantKept && !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("retained %s = %v, want %v", name, err == nil, wantKept)
				}
			}
		})
	}
}

func leaseTestClaim(home, runtime, stage, name, id string) (engine.RuntimeOwner, error) {
	owner, err := ClaimRuntime(home, runtime, stage, name, id)
	if err != nil || !strings.HasPrefix(os.Getenv("LEASE_TEST_FAULT"), "lost-ack") {
		return owner, err
	}
	gate := leaseTestEvent("claim-before-ack")
	defer gate.Close()
	if !leaseTestGate(gate) {
		return nil, errors.New("claim barrier closed")
	}
	// Disconnect only the report pipe. The watchdog still owns the durable
	// claim and must see the controller close the start gate before returning.
	null, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		return nil, err
	}
	defer null.Close()
	if err = unix.Dup2(int(null.Fd()), 4); err != nil {
		return nil, err
	}
	unix.CloseOnExec(4)
	poll := []unix.PollFd{{Fd: 3, Events: unix.POLLHUP}}
	for {
		if _, err = unix.Poll(poll, 6000); errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil || poll[0].Revents&unix.POLLHUP == 0 {
			return nil, errors.New("controller did not close authorization")
		}
		return owner, nil
	}
}

func leaseTestEvent(event string) net.Conn {
	c, err := net.Dial("unix", filepath.Join(os.Getenv("LEASE_TEST_DIR"), "socket"))
	if err != nil {
		panic(err)
	}
	fmt.Fprintln(c, event, os.Getpid())
	return c
}

func leaseTestGate(c net.Conn) bool {
	line, err := bufio.NewReader(c).ReadString('\n')
	return err == nil && line == "proceed\n"
}

func leaseTestFake(args []string) int {
	dir := os.Getenv("LEASE_TEST_DIR")
	marker := filepath.Join(dir, "runtime")
	log := func(line string) {
		f, err := os.OpenFile(filepath.Join(dir, "calls"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			panic(err)
		}
		fmt.Fprintln(f, line)
		f.Close()
	}
	for len(args) > 0 && strings.HasPrefix(args[0], "--") {
		args = args[1:]
	}
	if args[0] != "container" {
		log(args[0])
	}
	switch args[0] {
	case "run":
		if os.Getenv("LEASE_TEST_FAULT") == "start-failure" {
			return 125
		}
		c := leaseTestEvent("run")
		defer c.Close()
		if !leaseTestGate(c) {
			return 125
		}
		if err := os.WriteFile(marker, nil, 0600); err != nil {
			panic(err)
		}
		leaseTestEvent("created").Close()
		if !leaseTestGate(c) {
			return 125
		}
		fmt.Fprintln(os.Stdout, "client stdout")
		fmt.Fprintln(os.Stderr, "client stderr")
		log("client-exit")
		return 42
	case "stop":
		if _, err := os.Stat(marker); err != nil {
			leaseTestEvent("stop-missing").Close()
			return 1
		}
		leaseTestEvent("stop-found").Close()
	case "rm":
		os.Remove(marker)
	case "container":
		log("exists")
		if fault := os.Getenv("LEASE_TEST_FAULT"); fault == "ambiguous" || fault == "lost-ack-unknown" {
			return 125
		}
		if _, err := os.Stat(marker); errors.Is(err, os.ErrNotExist) {
			return 1
		}
	}
	return 0
}

func leaseTestController() int {
	s := Store{Home: os.Getenv("LEASE_TEST_HOME")}
	l, err := s.OpenLease(os.Getenv("LEASE_TEST_RUNTIME"))
	if err != nil {
		panic(err)
	}
	bin := filepath.Join(os.Getenv("LEASE_TEST_DIR"), "podman")
	if os.Getenv("LEASE_TEST_FAULT") == "ack-cancel" {
		if err := leaseTestCancelAtACK(s, l, bin); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		return 0
	}
	return leaseTestLaunch(s, l, bin)
}

// Read the real watchdog's ACK, then cancel using the authorization pipe
// without ever granting start. The ACK itself is the sequencing event.
func leaseTestCancelAtACK(s Store, l *Lease, bin string) error {
	stage, err := l.Stage()
	if err != nil {
		return err
	}
	if _, err = runstage.CreateRunDirs(stage, l.Runtime()); err != nil {
		return err
	}
	control, authorize, err := os.Pipe()
	if err != nil {
		return err
	}
	defer control.Close()
	defer authorize.Close()
	report, reply, err := os.Pipe()
	if err != nil {
		return err
	}
	defer report.Close()
	defer reply.Close()
	cmd := exec.Command(os.Args[0], podman.WatchdogCommand, "leased", bin, s.Home, l.Runtime(), stage, "--default-mounts-file=/dev/null", "run")
	cmd.ExtraFiles = []*os.File{control, reply}
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err = cmd.Start(); err != nil {
		return err
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	control.Close()
	reply.Close()
	report.SetReadDeadline(time.Now().Add(8 * time.Second))
	var ack [1]byte
	if _, err = io.ReadFull(report, ack[:]); err != nil || ack[0] != runstage.WatchdogReady {
		return fmt.Errorf("lease ACK = %q: %v", ack, err)
	}
	authorize.Close()
	return cmd.Wait()
}

func leaseTestLaunch(s Store, l *Lease, bin string) int {
	e := &podman.Engine{Home: s.Home, Bin: bin, Getenv: func(name string) string {
		if name == "PADDOCK_INIT" {
			return os.Args[0]
		}
		return ""
	}}
	return leaseTestRun(e, l, &plan.Plan{Engine: "podman", Phase: plan.PhaseSetup, Workdir: "/", Network: plan.Network{Policy: "none"}, Argv: []string{"/bin/true"}})
}

func leaseTestRun(e *podman.Engine, l *Lease, p *plan.Plan) int {
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGUSR1)
	defer cancel()
	image := engine.Image{ID: "sha256:" + strings.Repeat("1", 64), OS: "linux", Arch: "amd64"}
	code, err := e.Run(ctx, p, engine.Options{Preparation: &engine.Preparation{Image: image, Lease: l, Stdout: os.Stdout, Stderr: os.Stderr}})
	fmt.Printf("code=%d err=%t\n", code, err != nil)
	return 0
}
