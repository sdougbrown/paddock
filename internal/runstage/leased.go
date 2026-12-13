package runstage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"time"

	"github.com/sdougbrown/paddock/internal/engine"
	"golang.org/x/sys/unix"
)

const (
	leaseStart     = 's'
	leaseResize    = 'w'
	leaseStarted   = 'a'
	leaseReaped    = 'r'
	leaseFailed    = 'f'
	leaseUnclaimed = 'u'
)

// LeasedCancelTimeout bounds a nonresponsive start client after cancellation.
// Reaping a forcibly killed client does not prove that it settled safely.
var LeasedCancelTimeout = 30 * time.Second

// LeasedResult leaves staging with the controller only if the watchdog could
// not have claimed it. Missing ACK or an uncertain claim is not a refusal.
type LeasedResult struct {
	Code      int
	Unclaimed bool
}

// RunLeased uses private inherited pipes, not stdin or worker output, for
// ownership ACK, start authorization, and the exact start client's status.
// Closing the controller pipe is cancellation whether or not Run is alive.
func RunLeased(ctx context.Context, cmd *exec.Cmd, beforeStart func() error) (LeasedResult, error) {
	result := LeasedResult{Code: 1, Unclaimed: true}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	var resize chan os.Signal
	if leasedTTY(cmd) {
		defer saveLeaseTerminal(cmd)()
		// Subscribe before the handoff: a resize before start must still
		// reach the new attached client, not the detached watchdog itself.
		resize = make(chan os.Signal, 1)
		signal.Notify(resize, syscall.SIGWINCH)
		defer signal.Stop(resize)
	}
	w, report, err := spawnWatchdog(cmd)
	if err != nil {
		return result, err
	}
	defer report.Close()
	result.Unclaimed = false
	var frame [2]byte
	report.SetReadDeadline(time.Now().Add(WatchdogReadyTimeout))
	join := onCancel(ctx, func() {
		w.w.Close()
		report.SetReadDeadline(time.Now())
	})
	_, err = io.ReadFull(report, frame[:1])
	join()
	report.SetReadDeadline(time.Time{})
	if err != nil || frame[0] != WatchdogReady || ctx.Err() != nil {
		result.Unclaimed = settleBeforeStart(w, report, frame[0], err)
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		return result, errors.New("leased runtime watchdog did not acknowledge ownership")
	}
	if ctx.Err() == nil && beforeStart != nil {
		if prepareErr := beforeStart(); prepareErr != nil {
			result.Unclaimed = settleBeforeStart(w, report, WatchdogReady, nil)
			return result, errors.Join(prepareErr, ctx.Err())
		}
	}
	finished := make(chan struct{})
	defer onCancel(ctx, func() {
		w.w.Close()
		// Allow the watchdog its own client timeout and a teardown window.
		// If it cannot respond, killing it proves nothing about the backend.
		select {
		case <-finished:
		case <-time.After(2 * LeasedCancelTimeout):
			_ = cmd.Process.Kill()
		}
	})()
	defer close(finished)
	if ctx.Err() == nil {
		_, err = w.w.Write([]byte{leaseStart})
	}
	if err != nil || ctx.Err() != nil {
		w.w.Close()
	}
	if resize != nil {
		done, joined := make(chan struct{}), make(chan struct{})
		go forwardLeaseResize(w.w, resize, done, joined)
		defer func() {
			close(done)
			w.w.Close()
			<-joined
		}()
	}
	_, readErr := io.ReadFull(report, frame[:1])
	started := readErr == nil && frame[0] == leaseStarted
	if started {
		_, readErr = io.ReadFull(report, frame[:1])
	}
	if readErr == nil && (frame[0] == leaseReaped || frame[0] == leaseFailed) {
		_, readErr = io.ReadFull(report, frame[1:])
	}
	w.w.Close()
	waitErr := cmd.Wait() // drains the worker's stdout/stderr copies
	if readErr != nil || !cmd.ProcessState.Success() {
		return result, errors.Join(errors.New("leased runtime teardown not proven"), ctx.Err(), waitErr)
	}
	if waitErr != nil {
		return result, fmt.Errorf("leased runtime stream copy: %w", waitErr)
	}
	if ctx.Err() != nil {
		return result, ctx.Err()
	}
	if !started || frame[0] != leaseReaped {
		if frame[0] == leaseFailed && frame[1] != 0 {
			return result, fmt.Errorf("leased runtime start: %w", syscall.Errno(frame[1]))
		}
		return result, errors.New("leased runtime start failed")
	}
	result.Code = int(frame[1])
	return result, nil
}

func leasedTTY(cmd *exec.Cmd) bool {
	stdin, ok := cmd.Stdin.(*os.File)
	return ok && IsTTY(stdin)
}

func forwardLeaseResize(control *os.File, signals <-chan os.Signal, done <-chan struct{}, joined chan<- struct{}) {
	defer close(joined)
	for {
		select {
		case <-done:
			return
		case <-signals:
			if _, err := control.Write([]byte{leaseResize}); err != nil {
				return
			}
		}
	}
}

func onCancel(ctx context.Context, f func()) func() {
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(done)
		f()
	})
	return func() {
		if !stop() {
			<-done
		}
	}
}

func settleBeforeStart(w *WatchdogHandle, report *os.File, first byte, readErr error) bool {
	w.w.Close()
	// The claim may have committed even when we did not see an ACK. Let the
	// watchdog see EOF and prove teardown before escalating a hung watchdog.
	defer killOnLeaseTimeout(w.cmd.Process)()
	report.SetReadDeadline(time.Now().Add(LeasedCancelTimeout))
	if readErr != nil {
		var frame [1]byte
		if _, err := io.ReadFull(report, frame[:]); err == nil {
			first = frame[0]
		}
	}
	_, _ = io.Copy(io.Discard, report)
	return w.cmd.Wait() == nil && first == leaseUnclaimed
}

func killOnLeaseTimeout(process *os.Process) func() {
	done := make(chan struct{})
	timer := time.AfterFunc(LeasedCancelTimeout, func() {
		defer close(done)
		_ = process.Kill()
	})
	return func() {
		if !timer.Stop() {
			<-done
		}
	}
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
		report.Write([]byte{leaseUnclaimed})
		return 0
	}
	owner, err := claim()
	if errors.Is(err, engine.ErrRuntimeUnclaimed) {
		report.Write([]byte{leaseUnclaimed})
		return 0
	}
	if err != nil {
		return 2
	}
	defer removeSecretsFile(dirs.Secrets)
	defer saveLeaseTerminal(client)()
	_, ackErr := report.Write([]byte{WatchdogReady})
	var b [1]byte
	started, settled, code := false, true, 1
	var activeErr error
	var startErrno syscall.Errno
	if ackErr == nil {
		if n, _ := control.Read(b[:]); n == 1 && b[0] == leaseStart && !controllerGone(control) {
			if err := client.Start(); err == nil {
				started = true
				waitErr := reapLeaseClient(control, client, func() bool {
					activeErr = owner.Activate()
					if activeErr == nil {
						_, ackErr = report.Write([]byte{leaseStarted})
					}
					return activeErr == nil && ackErr == nil
				}, stop)
				code, err = ExitCode(waitErr)
				// A killed Podman may have handed work to a monitor before
				// dying. Its wait status alone cannot rule out a late start.
				settled = false
				if client.ProcessState != nil {
					ws, ok := client.ProcessState.Sys().(syscall.WaitStatus)
					settled = err == nil && ok && ws.Exited()
				}
			} else {
				// Report only the OS cause, never client argv or environment.
				errors.As(err, &startErrno)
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
		report.Write([]byte{leaseFailed, byte(startErrno)})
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

func reapLeaseClient(control *os.File, client *exec.Cmd, activate func() bool, stop func()) error {
	settled := make(chan struct{})
	orphan := make(chan struct{})
	joined := make(chan struct{})
	go func() {
		defer close(orphan)
		if !leasedTTY(client) {
			_, _ = io.Copy(io.Discard, control)
			return
		}
		var buf [64]byte
		for {
			n, err := control.Read(buf[:])
			for _, frame := range buf[:n] {
				if frame == leaseResize {
					// Podman samples the terminal on attach and on SIGWINCH.
					// Only this exact start/attach client gets the signal.
					_ = client.Process.Signal(syscall.SIGWINCH)
					break
				}
			}
			if err != nil {
				return
			}
		}
	}()
	failed := make(chan struct{})
	go func() {
		defer close(joined)
		select {
		case <-settled:
			return
		case <-orphan:
		case <-failed:
		}
		defer killOnLeaseTimeout(client.Process)()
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
	if !activate() {
		close(failed)
	}
	err := client.Wait()
	close(settled)
	control.Close()
	<-orphan
	<-joined
	return err
}
