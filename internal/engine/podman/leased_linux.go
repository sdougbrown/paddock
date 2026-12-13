package podman

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"syscall"

	"github.com/sdougbrown/paddock/internal/config"
	"github.com/sdougbrown/paddock/internal/engine"
	"github.com/sdougbrown/paddock/internal/runstage"
)

func (e *Engine) runLeased(ctx context.Context, name, stage string, client *exec.Cmd, beforeStart func() error) (runstage.LeasedResult, error) {
	exe, entry, err := e.watchdogEntry()
	if err != nil {
		return runstage.LeasedResult{Code: 1, Unclaimed: true}, err
	}
	args := append(append([]string{}, entry...), "leased", e.bin(), e.Home, name, stage)
	// The invocation prefix is reconstructed by the watchdog for the same
	// direct controlled configuration used by its stop and absence calls.
	args = append(args, client.Args[len(e.invocation()):]...)
	cmd := exec.Command(exe, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = client.Stdin, client.Stdout, client.Stderr
	return runstage.RunLeased(ctx, cmd, beforeStart)
}

func runLeasedWatchdog(args []string, claim engine.ClaimRuntime) int {
	if len(args) < 5 || claim == nil || args[4] != "--default-mounts-file=/dev/null" {
		return 2
	}
	bin, home, name, stage := args[0], args[1], args[2], args[3]
	e, err := (Engine{Bin: bin}).forPreparation()
	if err != nil {
		return 2
	}
	client := e.command(context.Background(), args[4:]...)
	client.Stdin, client.Stdout, client.Stderr = os.Stdin, os.Stdout, os.Stderr
	// Do not leave a live client holding streams if the watchdog is killed.
	// Linux ties Pdeathsig to this thread, so keep it until Wait completes.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	client.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	return runstage.ServeLeased(func() (engine.RuntimeOwner, error) {
		return claim(home, name, stage, config.EnginePodman, fmt.Sprintf("watchdog:%d", os.Getpid()))
	}, client, func() {
		_ = e.stopContainer(name, runstage.OrphanStopGrace)
	}, func() error {
		_ = e.cli("rm", "--force", name)
		return e.confirmAbsent(name)
	}, runstage.RunDirectories(stage, name))
}
