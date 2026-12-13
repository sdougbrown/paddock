package runstage

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"syscall"
	"time"

	"github.com/sdougbrown/paddock/internal/engine"
	"golang.org/x/sys/unix"
)

const (
	leaseStart   = 's'
	leaseStarted = 'a'
	leaseReaped  = 'r'
	leaseFailed  = 'f'
)

// LeasedCancelTimeout bounds a nonresponsive start client after cancellation.
// Reaping a forcibly killed client does not prove that it settled safely.
var LeasedCancelTimeout = 30 * time.Second

// RunLeased uses private inherited pipes, not stdin or worker output, for
// ownership ACK, start authorization, and the exact start client's status.
// Closing the controller pipe is cancellation whether or not Run is alive.
func RunLeased(ctx context.Context, cmd *exec.Cmd) (int, error) {
	if err := ctx.Err(); err != nil {
		return 1, err
	}
	w, report, err := spawnWatchdog(cmd)
	if err != nil {
		return 1, err
	}
	defer report.Close()
	cancelled := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		w.w.Close()
		close(cancelled)
	})
	defer func() {
		if !stop() {
			<-cancelled
		}
	}()
	var frame [2]byte
	report.SetReadDeadline(time.Now().Add(WatchdogReadyTimeout))
	_, err = io.ReadFull(report, frame[:1])
	report.SetReadDeadline(time.Time{})
	if err != nil || frame[0] != WatchdogReady {
		w.w.Close()
		// No start request was ever sent; a stalled pre-ACK watchdog can
		// be reaped without risking a late start. An uncertain durable
		// claim must still be retained by the store.
		cmd.Process.Kill()
		cmd.Wait()
		return 1, errors.New("leased runtime watchdog did not acknowledge ownership")
	}
	if ctx.Err() == nil {
		_, err = w.w.Write([]byte{leaseStart})
	}
	if err != nil || ctx.Err() != nil {
		w.w.Close()
	}
	_, readErr := io.ReadFull(report, frame[:1])
	started := readErr == nil && frame[0] == leaseStarted
	if started {
		_, readErr = io.ReadFull(report, frame[:1])
	}
	if readErr == nil && frame[0] == leaseReaped {
		_, readErr = io.ReadFull(report, frame[1:])
	}
	w.w.Close()
	waitErr := cmd.Wait() // drains the worker's stdout/stderr copies
	if readErr != nil || waitErr != nil {
		return 1, errors.New("leased runtime teardown not proven")
	}
	if ctx.Err() != nil {
		return 1, ctx.Err()
	}
	if !started || frame[0] != leaseReaped {
		return 1, errors.New("leased runtime start failed")
	}
	return int(frame[1]), nil
}

// ServeLeased is the watchdog half. Early stops may miss a late start, so
// only a post-reap backend check can authorize removing staging and pins.
func ServeLeased(claim func() (engine.RuntimeOwner, error), client *exec.Cmd, stop func(), teardown func() error, dirs RunDirs) int {
	if unix.SetNonblock(3, true) != nil {
		return 2
	}
	control, report := os.NewFile(3, "lease-control"), os.NewFile(4, "lease-report")
	for _, f := range []*os.File{control, report} {
		st, err := f.Stat()
		if err != nil || st.Mode()&os.ModeNamedPipe == 0 {
			return 2
		}
		unix.CloseOnExec(int(f.Fd()))
		defer f.Close()
	}
	if controllerGone(control) {
		return 2
	}
	owner, err := claim()
	if err != nil {
		return 2
	}
	_, ackErr := report.Write([]byte{WatchdogReady})
	var b [1]byte
	started, settled, code := false, true, 1
	var activeErr error
	if ackErr == nil {
		if n, _ := control.Read(b[:]); n == 1 && b[0] == leaseStart && !controllerGone(control) {
			if err := client.Start(); err == nil {
				started = true
				activeErr = owner.Activate()
				if activeErr == nil {
					_, ackErr = report.Write([]byte{leaseStarted})
				}
				waitErr := reapLeaseClient(control, client, activeErr != nil || ackErr != nil, stop)
				code, err = ExitCode(waitErr)
				// A killed Podman may have handed work to a monitor before
				// dying. Its wait status alone cannot rule out a late start.
				settled = false
				if client.ProcessState != nil {
					ws, ok := client.ProcessState.Sys().(syscall.WaitStatus)
					settled = err == nil && ok && ws.Exited()
				}
			}
		}
	}
	teardownErr := teardown()
	if !settled || teardownErr != nil || owner.Complete() != nil {
		return 1
	}
	dirs.Remove()
	if activeErr != nil {
		return 1
	}
	if started {
		report.Write([]byte{leaseReaped, byte(code)})
	} else {
		report.Write([]byte{leaseFailed})
	}
	return 0
}

func controllerGone(f *os.File) bool {
	fds := []unix.PollFd{{Fd: int32(f.Fd()), Events: unix.POLLHUP}}
	for {
		_, err := unix.Poll(fds, 0)
		if err == unix.EINTR {
			continue
		}
		return err != nil || fds[0].Revents != 0
	}
}

func reapLeaseClient(control *os.File, client *exec.Cmd, cancel bool, stop func()) error {
	settled := make(chan struct{})
	orphan := make(chan struct{})
	joined := make(chan struct{})
	go func() {
		defer close(orphan)
		_, _ = io.Copy(io.Discard, control)
	}()
	go func() {
		defer close(joined)
		if !cancel {
			select {
			case <-settled:
				return
			case <-orphan:
			}
		}
		killed := make(chan struct{})
		kill := time.AfterFunc(LeasedCancelTimeout, func() {
			_ = client.Process.Kill()
			close(killed)
		})
		defer func() {
			if !kill.Stop() {
				<-killed
			}
		}()
		for {
			select {
			case <-settled:
				return
			default:
			}
			stop()
			select {
			case <-settled:
				return
			case <-time.After(PendingRetry):
			}
		}
	}()
	err := client.Wait()
	close(settled)
	control.Close()
	<-orphan
	<-joined
	return err
}
