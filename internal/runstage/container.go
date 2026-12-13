package runstage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/sdougbrown/paddock/internal/engine"
	"github.com/sdougbrown/paddock/internal/initcfg"
	"github.com/sdougbrown/paddock/internal/plan"
	"github.com/sdougbrown/paddock/internal/resolve"
)

// Finisher is a started watchdog; Finish tells it the run ended normally.
type Finisher interface{ Finish() }

// ContainerOps carries the runtime-specific operations of a container
// engine. Everything else in a container run — staging, mounts, the init
// config, supervision, watchdog handshake, exit codes — is shared, in
// ContainerRun.
type ContainerOps struct {
	// EngineName is the plan engine this runtime serves; the plan check and
	// the start error name it.
	EngineName  string
	Preparation *engine.Preparation
	Worker      *engine.Worker
	RunLeased   func(context.Context, string, string, *exec.Cmd, func() error) (LeasedResult, error)
	// RunLabel prefixes start errors, e.g. "podman run".
	RunLabel string
	// ClientEnv overrides host runtime settings, never the guest environment.
	ClientEnv []string
	// Test hooks: a non-empty TestImage skips image builds and the
	// paddock-init mount, and runs TestEntrypoint with TestArgs instead.
	TestImage, TestEntrypoint string
	TestArgs                  []string
	TestStartDelay            time.Duration
	// Getenv and Lookup resolve the invoking environment.
	Getenv           func(string) string
	Lookup           func(string) (string, bool)
	Home             string
	StateRoot        string
	Stdin            *os.File
	Stdout           io.Writer
	Stderr           io.Writer
	CancelGrace      time.Duration
	StopGrace        int
	SecretsGrace     time.Duration
	SecretsStartWait time.Duration
	SignalQueued     func(os.Signal)
	Debugf           func(format string, args ...any)
	// SignalContainer, StopContainer, and IsRunning are the runtime's
	// supervision operations.
	SignalContainer func(name string, sig os.Signal) bool
	StopContainer   func(name string, grace int) error
	IsRunning       func(name string) bool
	// EnsureImages builds the image chain and stages the paddock-init
	// binary. It returns the image tag, the staged binary directory, and
	// the entrypoint path.
	EnsureImages func(ctx context.Context, p *plan.Plan) (image, binDir, entry string, err error)
	// Watchdog starts the crash watchdog for name; Finish on the returned
	// handle tells it the run ended normally.
	Watchdog func(name string, dirs RunDirs) (Finisher, error)
	// Argv builds the full command — the runtime binary first — for the
	// staged run.
	Argv func(s ContainerArgv) []string
}

// ContainerArgv is everything the runtime's argv builder needs. It holds no
// secret values.
type ContainerArgv struct {
	Name        string
	TTY         bool
	CPUs        int
	Memory      string
	Mounts      []GuestMount
	Workdir     string
	Env         []string
	Entrypoint  string
	Image       string
	Args        []string
	Preparation bool
	PinnedImage bool
	NetworkNone bool
}

// OrphanStopGrace is the stop grace, in seconds, for a container whose
// paddock side died without waiting on it: the in-process stop here and the
// engines' crash watchdogs share one number, so a tuned grace applies
// everywhere.
const OrphanStopGrace = 2

// ContainerRun runs a container-engine plan to completion: staging, image
// chain, watchdog, supervision, and exit-code propagation. The runtime's
// shape comes from ops; the sequence is shared.
func ContainerRun(ctx context.Context, p *plan.Plan, verify bool, ops ContainerOps) (int, error) {
	if p.Engine != "" && p.Engine != ops.EngineName {
		return 1, fmt.Errorf("plan engine %q is not %s", p.Engine, ops.EngineName)
	}
	if p.Workdir == "" {
		return 1, errors.New("plan has no workdir")
	}
	var reservedName string
	prep, worker := ops.Preparation, ops.Worker
	if prep != nil && worker != nil {
		return 1, errors.New("cannot prepare and run a worker in the same container")
	}
	if (prep != nil || worker != nil) != (ops.RunLeased != nil) {
		return 1, errors.New("preparation and prepared workers require a leased watchdog")
	}
	var lease engine.RuntimeLease
	if worker != nil {
		lease = worker.Lease
	}
	if prep != nil {
		lease = prep.Lease
		ops.Stdin, ops.Stdout, ops.Stderr = nil, prep.Stdout, prep.Stderr
		ops.Getenv = func(string) string { return "" }
	}
	if ops.RunLeased != nil {
		if lease == nil {
			return 1, errors.New("leased watchdog requires a runtime lease")
		}
		reservedName = lease.Runtime()
		if reservedName == "" {
			return 1, errors.New("lease has no runtime name")
		}
		stage, err := lease.Stage()
		if err != nil {
			return 1, err
		}
		ops.StateRoot = stage
	}
	name, tdir, err := PreflightRun(p, ops.Home, ops.StateRoot, reservedName, nil)
	if err != nil {
		return 1, err
	}
	var maskTargets []string
	if prep == nil {
		runRoot := RunRoot(ops.StateRoot, name)
		if worker != nil {
			// This lease's staging is engine-owned, not a profile alias.
			runRoot = ""
		}
		maskTargets, err = resolve.PreparedMaskTargets(ops.Home, p.Mounts, tdir, runRoot)
		if err != nil {
			return 1, err
		}
	}
	secrets, err := ResolveSecrets(p.Env, ops.Lookup)
	if err != nil {
		return 1, err
	}
	u, err := HostUser()
	if err != nil {
		return 1, fmt.Errorf("host user: %w", err)
	}
	// The guest HOME is the host's $HOME, from which avenor derives the
	// Claude transcript path.
	u.Home = ops.Home
	if prep != nil {
		u.Home = plan.PrepHome
	}

	image, binDir, entry := ops.TestImage, "", ops.TestEntrypoint
	if image == "" {
		if image, binDir, entry, err = ops.EnsureImages(ctx, p); err != nil {
			return 1, err
		}
	}

	sigs := make(chan os.Signal, 4)
	signal.Notify(sigs, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	defer signal.Stop(sigs)

	dirs, err := CreateRunDirs(ops.StateRoot, name)
	if err != nil {
		return 1, err
	}
	var wd Finisher
	handedOff := false
	defer func() {
		if handedOff {
			return
		}
		dirs.Remove()
		if wd != nil {
			wd.Finish()
		}
	}()
	if ops.RunLeased == nil {
		if wd, err = ops.Watchdog(name, dirs); err != nil {
			return 1, err
		}
	}

	layout := MountLayout{Dirs: dirs, BinDir: binDir, TranscriptDir: tdir}
	if len(p.Claude.ManagedSettings) > 0 {
		layout.UserSettings = StagedSettings(dirs)
		layout.UserSettingsAt = UserSettingsPath(u.Home)
	}
	mounts, err := GuestMounts(p, layout)
	if err != nil {
		return 1, err
	}
	masks, err := PreparedMasks(ops.Home, maskTargets, dirs, false)
	if err != nil {
		return 1, err
	}
	mounts = append(mounts, masks...)
	if worker != nil {
		for _, m := range worker.Mounts {
			mounts = append(mounts, GuestMount{m.Host, m.Guest, true})
		}
	}
	// pinit marks the config's transcript dir writable for the agent.
	st, err := Stage(p, u, ops.Getenv, tdir, dirs, mounts, verify)
	if err != nil {
		return 1, err
	}
	cfg := st.Cfg
	if worker != nil {
		cfg.BinPaths = worker.BinPaths
		if worker.Dependencies != "" {
			cfg.Env = append(cfg.Env, dependenciesEnv+"="+worker.Dependencies)
		}
	}
	if err := initcfg.Write(filepath.Join(dirs.State, filepath.Base(initcfg.ConfigPath)), cfg); err != nil {
		return 1, err
	}
	if secrets != nil && ops.RunLeased == nil {
		if err := WriteSecrets(dirs.Secrets, secrets); err != nil {
			return 1, err
		}
	}

	argv := ops.Argv(ContainerArgv{
		Name:        name,
		TTY:         IsTTY(ops.Stdin),
		CPUs:        p.Limits.CPUs,
		Memory:      p.Limits.Memory,
		Mounts:      mounts,
		Workdir:     p.Workdir,
		Env:         st.Pass,
		Entrypoint:  entry,
		Image:       image,
		Args:        ops.TestArgs,
		Preparation: prep != nil,
		PinnedImage: lease != nil,
		NetworkNone: p.Network.Policy == initcfg.PolicyNone,
	})
	ops.Debugf("%s", strings.Join(argv, " "))

	cmd := exec.Command(argv[0], argv[1:]...)
	if len(ops.ClientEnv) != 0 {
		cmd.Env = append(cmd.Environ(), ops.ClientEnv...)
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = ops.Stdin, ops.Stdout, ops.Stderr

	if ops.TestStartDelay > 0 {
		select {
		case <-ctx.Done():
		case <-time.After(ops.TestStartDelay):
		}
	}
	if err := ctx.Err(); err != nil {
		return 1, err
	}
	signalCtx := ctx
	if ops.RunLeased != nil {
		// The watchdog owns cancellation/teardown; only forward explicit
		// signals on this side, preserving the existing guest signal queue.
		signalCtx = context.WithoutCancel(ctx)
	} else {
		if err := cmd.Start(); err != nil {
			return 1, fmt.Errorf("%s: %w", ops.RunLabel, err)
		}
	}

	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		sup := NewSupervisor(SupervisorConfig{
			Send:             ops.SignalContainer,
			Stop:             ops.StopContainer,
			IsRunning:        ops.IsRunning,
			SecretsStartWait: ops.SecretsStartWait,
			SecretsGrace:     ops.SecretsGrace,
			CancelGrace:      ops.CancelGrace,
			StopGrace:        ops.StopGrace,
			Debugf:           ops.Debugf,
			SignalQueued:     ops.SignalQueued,
		})
		sup.ForwardSignals(signalCtx, name, sigs, done)
	}()
	watchSecrets := func() {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sup := NewSupervisor(SupervisorConfig{
				IsRunning:        ops.IsRunning,
				SecretsStartWait: ops.SecretsStartWait,
				SecretsGrace:     ops.SecretsGrace,
			})
			sup.RemoveSecretsOnceRunning(name, dirs.Secrets, done)
		}()
	}

	join := func() { close(done); wg.Wait() }
	if ops.RunLeased != nil {
		defer join()
		var writeSecrets func() error
		if secrets != nil {
			writeSecrets = func() error {
				if err := WriteSecrets(dirs.Secrets, secrets); err != nil {
					removeSecretsFile(dirs.Secrets)
					return err
				}
				watchSecrets()
				return nil
			}
		}
		result, err := ops.RunLeased(ctx, name, ops.StateRoot, cmd, writeSecrets)
		handedOff = !result.Unclaimed
		return result.Code, err
	}

	if secrets != nil {
		watchSecrets()
	}
	waitErr := cmd.Wait()
	join()
	code, err := ExitCode(waitErr)
	if err != nil {
		return 1, err
	}
	if exitErr, ok := waitErr.(*exec.ExitError); ok {
		if ws, wsOK := exitErr.Sys().(syscall.WaitStatus); wsOK && ws.Signaled() {
			// The client died without the container's own exit; stop it
			// promptly: nothing is left to wait on the guest.
			ops.StopContainer(name, OrphanStopGrace)
		}
	}
	return code, nil
}
