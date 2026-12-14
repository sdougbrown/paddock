package runstage

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/sdougbrown/paddock/internal/initcfg"
	"github.com/sdougbrown/paddock/internal/instance"
	"github.com/sdougbrown/paddock/internal/plan"
)

func containerRunShared(ctx context.Context, p *plan.Plan, verify bool, ops ContainerOps) (code int, err error) {
	if verify {
		return 1, errors.New("--verify is not supported with --instance")
	}
	spec := instance.SpecFromPlan(p)
	spec.Engine = ops.EngineName
	if spec.Writable && !p.Instance.AllowSharedWrite {
		return 1, errors.New("shared writable mounts require allow_shared_write")
	}
	secrets, err := ResolveSecrets(p.Env, ops.Lookup)
	if err != nil {
		return 1, err
	}
	u, err := HostUser()
	if err != nil {
		return 1, err
	}
	u.Home = ops.Home
	id, err := NewRunName()
	if err != nil {
		return 1, err
	}
	sigs := make(chan os.Signal, 4)
	signal.Notify(sigs, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	defer signal.Stop(sigs)
	tdir := RunTranscriptDir(ops.Home, p)
	alive := func(m instance.Meta) bool { return m.Container != "" && ops.IsRunning(m.Container) }
	runtimeOps := instance.RuntimeOps{IsAlive: alive, Stop: func(m instance.Meta) error {
		return StopIfRunning(m.Container, ops.IsRunning, ops.StopContainer)
	}, Start: func(dir string, m *instance.Meta) error {
		image, bin, entry, err := ops.EnsureImages(ctx, p)
		if err != nil {
			return err
		}
		name, err := NewRunName()
		if err != nil {
			return err
		}
		m.Container = name
		dirs, err := createRunDirs(filepath.Join(dir, "holder"))
		if err != nil {
			return err
		}
		workers := filepath.Join(dir, "workers")
		mounts, err := GuestMounts(p, MountLayout{Dirs: dirs, WorkersDir: workers, BinDir: bin, TranscriptDir: tdir})
		if err != nil {
			return err
		}
		holder := plan.Plan{Workdir: p.Workdir, Network: p.Network, Argv: []string{entry, initcfg.HoldRole}, Claude: plan.ClaudePlan{ManagedSettings: p.Claude.ManagedSettings}}
		st, err := Stage(&holder, u, func(string) string { return "" }, tdir, dirs, mounts, false)
		if err != nil {
			return err
		}
		if err := initcfg.Write(filepath.Join(dirs.State, "init.json"), st.Cfg); err != nil {
			return err
		}
		argv := ops.Argv(ContainerArgv{Name: name, Detach: true, NetworkNone: p.Network.Policy == initcfg.PolicyNone, CPUs: p.Limits.CPUs, Memory: p.Limits.Memory, Mounts: mounts, Workdir: p.Workdir, Entrypoint: entry, Image: image, Args: []string{initcfg.HoldRole}})
		debugf(ops, "%s", strings.Join(argv, " "))
		if out, err := exec.CommandContext(ctx, argv[0], argv[1:]...).CombinedOutput(); err != nil {
			ops.StopContainer(name, OrphanStopGrace)
			return fmt.Errorf("start holder: %w: %s", err, out)
		}
		if err := waitHolder(ctx, workers, name, ops); err != nil {
			return errors.Join(err, ops.StopContainer(name, OrphanStopGrace))
		}
		return nil
	}}
	runtimeOps.OnIdle = ops.OnIdle
	if runtimeOps.OnIdle == nil {
		runtimeOps.OnIdle = func(m instance.Meta) error {
			if m.IdleTTL == "" {
				return nil
			}
			ttl, err := time.ParseDuration(m.IdleTTL)
			if err != nil || ttl <= 0 {
				return err
			}
			return SpawnIdleReaper(ops.ReaperExe, ops.StateRoot, m.Key, m.IdleGen, ttl)
		}
	}
	store := instance.Store{StateRoot: ops.StateRoot}
	lease, err := store.Acquire(p.Instance.Key, spec, p.Instance.IdleTTL, id, runtimeOps)
	if err != nil {
		return 1, err
	}
	defer func() {
		if releaseErr := lease.Release(runtimeOps); releaseErr != nil {
			code, err = 1, errors.Join(err, releaseErr)
		}
	}()
	root, err := os.OpenRoot(lease.InstDir)
	if err != nil {
		return 1, err
	}
	defer root.Close()
	if secrets != nil {
		defer root.Remove(filepath.Join("workers", id, SecretsFile))
	}
	pass, err := stageWorker(root, p, u, ops.Getenv, tdir, lease, secrets)
	if err != nil {
		return 1, err
	}
	return runWorker(ctx, ops, lease, pass, sigs)
}

const holderDownRetries = 3

func debugf(ops ContainerOps, format string, args ...any) {
	if ops.Debugf != nil {
		ops.Debugf(format, args...)
	}
}

func waitHolder(ctx context.Context, workers, name string, ops ContainerOps) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	down := 0
	for {
		if _, err := os.Stat(filepath.Join(workers, initcfg.WorkersReadyName)); err == nil {
			return nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if ops.IsRunning(name) {
			down = 0
		} else {
			down++
			if down >= holderDownRetries {
				return errors.New("holder exited before readiness")
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for holder readiness: %w", ctx.Err())
		case <-time.After(PendingRetry):
		}
	}
}

func stageWorker(root *os.Root, p *plan.Plan, u initcfg.User, getenv func(string) string, tdir string, l *instance.Lease, secrets []byte) ([]string, error) {
	// Stage outside the writable bind. Publish by bounded rename so a guest
	// symlink cannot redirect a host write beyond the instance.
	temp, err := os.MkdirTemp(l.InstDir, "stage-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(temp)
	guest := filepath.Join(initcfg.WorkersDir, l.WorkerID)
	u.Home = filepath.Join(guest, "home")
	dirs := RunDirs{State: temp, Settings: temp}
	st, err := Stage(p, u, getenv, tdir, dirs, nil, false)
	if err != nil {
		return nil, err
	}
	for _, name := range []string{"home", "seed", "home-overlay"} {
		if err := os.MkdirAll(filepath.Join(temp, name), 0700); err != nil {
			return nil, err
		}
	}
	st.Cfg.Claude.ManagedSettings = nil
	files := []string{"home", "seed", "home-overlay", "init.json"}
	if secrets != nil {
		st.Cfg.Secrets = filepath.Join(guest, SecretsFile)
		if err := WriteSecrets(temp, secrets); err != nil {
			return nil, err
		}
		files = append(files, SecretsFile)
	}
	if err := initcfg.Write(filepath.Join(temp, "init.json"), st.Cfg); err != nil {
		return nil, err
	}
	for _, f := range files {
		if err := root.Rename(filepath.Join(filepath.Base(temp), f), filepath.Join("workers", l.WorkerID, f)); err != nil {
			return nil, err
		}
	}
	return st.Pass, nil
}

func runWorker(ctx context.Context, ops ContainerOps, l *instance.Lease, pass []string, sigs <-chan os.Signal) (int, error) {
	if err := ctx.Err(); err != nil {
		return 1, err
	}
	argv := ops.ExecArgv(l.Meta.Container, IsTTY(ops.Stdin), pass, []string{initcfg.InitPath, initcfg.ExecRole, l.WorkerID})
	debugf(ops, "%s", strings.Join(argv, " "))
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = ops.Stdin, ops.Stdout, ops.Stderr
	if err := cmd.Start(); err != nil {
		return 1, err
	}
	done := make(chan struct{})
	joined := make(chan struct{})
	send := func(sig string) bool {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		a := ops.ExecArgv(l.Meta.Container, false, nil, []string{initcfg.InitPath, initcfg.SignalRole, l.WorkerID, sig})
		debugf(ops, "%s", strings.Join(a, " "))
		return exec.CommandContext(ctx, a[0], a[1:]...).Run() == nil
	}
	sup := NewSupervisor(SupervisorConfig{
		CancelGrace:  ops.CancelGrace,
		StopGrace:    ops.StopGrace,
		Debugf:       ops.Debugf,
		SignalQueued: ops.SignalQueued,
		Send: func(_ string, sig os.Signal) bool {
			if _, err := os.Stat(filepath.Join(l.WorkerDir, "pid")); err != nil {
				return false
			}
			name, ok := SignalName(sig)
			return ok && send(name)
		},
		Stop: func(_ string, grace int) error {
			send("TERM")
			if grace > 0 {
				select {
				case <-done:
					return nil
				case <-time.After(time.Duration(grace) * time.Second):
				}
			}
			send("KILL")
			cmd.Process.Kill()
			return nil
		},
	})
	go func() { defer close(joined); sup.ForwardSignals(ctx, l.WorkerID, sigs, done) }()
	err := cmd.Wait()
	close(done)
	<-joined
	return ExitCode(err)
}
