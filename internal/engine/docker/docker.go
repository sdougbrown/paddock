// Package docker runs plans in Docker containers.
package docker

import (
	"context"
	"github.com/sdougbrown/paddock/internal/engine"
	"io"
	"os"
	"os/exec"
	"time"

	"github.com/sdougbrown/paddock/internal/resolve"
)

// Engine runs plans with the `docker` CLI. The zero value is usable.
//
// Runs work on any standard Docker host: the engine passes no user or
// namespace flags, so Docker's own defaults apply, and paddock-init drops
// privileges to the mapped agent account inside the container.
//
// Cleanup after a crash of the paddock process (SIGKILL, power loss of the
// parent) is done by a watchdog that Run starts by re-executing the running
// binary with the internal WatchdogCommand as its first argument. The one
// thing a program embedding Engine must wire is a call to Dispatch with its
// arguments before it handles them; otherwise the watchdog never signals
// readiness and Run fails.
type Engine struct {
	Bin       string // docker CLI; default "docker"
	Home      string // default: the user's home directory
	StateRoot string // default: <home>/.local/state/paddock
	CacheRoot string // default: resolve.CacheRoot(home)
	Stdin     *os.File
	Stdout    io.Writer
	Stderr    io.Writer
	Debug     bool
	Getenv    func(string) string

	// Test hooks: a non-empty testImage skips image builds and the
	// paddock-init mount and runs testEntrypoint with testArgs instead.
	testImage        string
	testEntrypoint   string
	testArgs         []string
	selfExe          string          // watchdog executable; default os.Executable()
	watchdogArgs     []string        // arguments that make selfExe run RunWatchdog; default [WatchdogCommand]
	cancelGrace      time.Duration   // how long after ctx is cancelled the host waits before `docker stop`
	stopGrace        int             // seconds that `docker stop` after a cancel gives the guest before killing it
	secretsGrace     time.Duration   // how long a running container may keep secrets.env before the host removes it
	secretsStartWait time.Duration   // how long the host waits for the container to run before it removes secrets.env anyway
	testStartDelay   time.Duration   // pause between preparing the run and starting `docker run`
	signalQueued     func(os.Signal) // called after forwardSignals queues a signal and tries the queue once
}

func (e *Engine) getenv(k string) string {
	return engine.Env(e.Getenv, k)
}

func (e *Engine) lookup(k string) (string, bool) {
	return engine.LookupEnv(e.Getenv, k)
}

func (e *Engine) defaults() error {
	engine.DefaultStreams(&e.Stdin, &e.Stdout, &e.Stderr)
	if e.Home == "" {
		h, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		e.Home = h
	}
	if e.StateRoot == "" {
		e.StateRoot = resolve.StateRoot(e.Home)
	}
	if e.CacheRoot == "" {
		e.CacheRoot = resolve.CacheRoot(e.Home)
	}
	if e.cancelGrace == 0 {
		e.cancelGrace = 10 * time.Second
	}
	if e.stopGrace == 0 {
		e.stopGrace = 10
	}
	if e.secretsGrace == 0 {
		e.secretsGrace = 30 * time.Second
	}
	if e.secretsStartWait == 0 {
		e.secretsStartWait = 2 * time.Minute
	}
	return nil
}

func (e *Engine) bin() string {
	if e.Bin != "" {
		return e.Bin
	}
	return "docker"
}

func (e *Engine) debugf(format string, a ...any) {
	if e.Debug {
		engine.Debugf(e.Stderr, format, a...)
	}
}

// cliTimeout bounds each short `docker` CLI call.
const cliTimeout = 5 * time.Second

// cliOutput runs one short `docker` CLI call under ctx, bounded by
// cliTimeout, and returns its standard output.
func (e *Engine) cliOutput(ctx context.Context, args ...string) ([]byte, error) {
	return e.cliRun(ctx, cliTimeout, args...)
}

// cliRun runs `docker args...` under ctx, bounded by timeout, and returns
// its standard output. Every `docker` call except build and run goes
// through it. WaitDelay bounds the wait for the output pipe after a timeout
// kill, in case a child of the CLI still holds it.
func (e *Engine) cliRun(ctx context.Context, timeout time.Duration, args ...string) ([]byte, error) {
	c, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(c, e.bin(), args...)
	cmd.WaitDelay = time.Second
	return cmd.Output()
}
