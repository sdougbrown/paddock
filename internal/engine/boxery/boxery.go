// Package boxery runs remote workers on leased pool VMs.
package boxery

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/sdougbrown/paddock/internal/config"
	"github.com/sdougbrown/paddock/internal/engine"
	"github.com/sdougbrown/paddock/internal/instance"
	"github.com/sdougbrown/paddock/internal/plan"
	"github.com/sdougbrown/paddock/internal/remote"
	"github.com/sdougbrown/paddock/internal/runstage"
)

type Engine struct {
	Bin, Home, StateRoot                  string
	Stdin                                 *os.File
	Stdout, Stderr                        io.Writer
	Debug                                 bool
	Getenv                                func(string) string
	ReaperExe                             string
	renewInterval, cancelGrace, stopGrace time.Duration
}

type boxeryTransport struct {
	e        Engine
	host, vm string
}

func (t boxeryTransport) Target() string { return t.vm }
func (t boxeryTransport) Run(ctx context.Context, c remote.Command) (int, error) {
	cmd := t.e.command(ctx, t.host, "ssh", t.vm, remote.ShellCommand(c.Script, c.Args))
	if t.e.Debug {
		fmt.Fprintf(t.e.Stderr, "paddock: boxery ssh %s\n", t.vm)
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = c.Stdin, c.Stdout, c.Stderr
	code, err := runstage.ExitCode(cmd.Run())
	if code == 255 {
		return code, fmt.Errorf("boxery ssh connection failed or remote command exited 255")
	}
	return code, err
}

func (e Engine) command(ctx context.Context, host string, args ...string) *exec.Cmd {
	if host != "" {
		args = append([]string{"--host", host}, args...)
	}
	cmd := exec.CommandContext(ctx, cmp.Or(e.Bin, "boxery"), args...)
	cmd.WaitDelay = 2 * time.Second
	return cmd
}

func validName(s string) bool {
	return s != "" && !strings.HasPrefix(s, "-") && strings.IndexFunc(s, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) < 0
}

func (e Engine) acquireLease(ctx context.Context, host string, ttl, wait int) (string, string, error) {
	out, err := e.command(ctx, host, "lease", "acquire", "--ttl", strconv.Itoa(ttl), "--wait", strconv.Itoa(wait)).Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 4 {
			return "", "", errors.New("no free boxery VM available within wait timeout")
		}
		return "", "", fmt.Errorf("boxery lease acquire: %w", err)
	}
	fields := strings.Fields(string(out))
	if len(fields) != 2 || !validName(fields[0]) {
		return "", "", errors.New("invalid boxery lease acquire output")
	}
	return fields[0], fields[1], nil
}

func (e Engine) renewLease(ctx context.Context, host, vm string, ttl int) error {
	if err := e.command(ctx, host, "lease", "renew", vm, "--ttl", strconv.Itoa(ttl)).Run(); err != nil {
		return fmt.Errorf("boxery lease renew: %w", err)
	}
	return nil
}

func (e Engine) releaseLease(host, vm string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := e.command(ctx, host, "lease", "release", vm).Run(); err != nil {
		return fmt.Errorf("boxery lease release: %w", err)
	}
	return nil
}

func StopBoxeryInstance(m instance.Meta) error { return (Engine{}).stop(m) }
func (e Engine) stop(m instance.Meta) error {
	if m.Engine != config.EngineBoxery || !validName(m.RemoteTarget) || m.RemoteLease == "" {
		return errors.New("invalid boxery instance metadata")
	}
	return e.releaseLease(m.Spec.BoxeryHost, m.RemoteTarget)
}

// Cancel the worker on renewal failure rather than continue past the lease.
func (e Engine) keepAlive(ctx context.Context, cancel context.CancelCauseFunc, b *plan.BoxeryPlan, vm string) func() {
	renewCtx, stop := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		tick := time.NewTicker(cmp.Or(e.renewInterval, time.Duration(b.TTLSeconds)*time.Second/3))
		defer tick.Stop()
		for {
			select {
			case <-renewCtx.Done():
				return
			case <-tick.C:
				attempt, end := context.WithTimeout(renewCtx, 30*time.Second)
				err := e.renewLease(attempt, b.Host, vm, b.TTLSeconds)
				end()
				if err != nil {
					if renewCtx.Err() == nil {
						cancel(err)
					}
					return
				}
			}
		}
	}()
	return func() { stop(); wg.Wait() }
}

func (e Engine) Run(ctx context.Context, p *plan.Plan, o engine.Options) (code int, err error) {
	b := p.Boxery
	if p.Engine != config.EngineBoxery || b == nil || !path.IsAbs(b.WorkdirRoot) || b.TTLSeconds < 60 || b.TTLSeconds > 28800 || b.WaitSeconds < 0 || (b.Host != "" && !validName(b.Host)) {
		return 1, errors.New("invalid boxery plan")
	}
	if o.Verify {
		return 1, errors.New("verify is not supported on boxery")
	}
	if err = config.CheckEngineCapabilities(p.Engine, p.Network.Policy, config.Limits{CPUs: p.Limits.CPUs, Memory: p.Limits.Memory}); err != nil {
		return 1, err
	}
	copyPlan := *p
	p = &copyPlan
	if p.Network.Policy == "" {
		p.Network.Policy = "host"
	}
	spec := instance.SpecFromPlan(p)
	if p.Instance != nil && spec.Writable && !p.Instance.AllowSharedWrite {
		return 1, errors.New("writable boxery instance requires instance.allow_shared_write")
	}
	engine.DefaultStreams(&e.Stdin, &e.Stdout, &e.Stderr)
	name, err := runstage.NewRunName()
	if err != nil {
		return 1, err
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	tr := boxeryTransport{e: e, host: b.Host}
	base := path.Join(b.WorkdirRoot, name)
	var snap remote.SnapshotInfo
	if p.Instance == nil {
		tr.vm, _, err = e.acquireLease(ctx, b.Host, b.TTLSeconds, b.WaitSeconds)
		if err != nil {
			return 1, err
		}
		defer func() { err = errors.Join(err, e.releaseLease(b.Host, tr.vm)) }()
	} else {
		opts := remote.InstanceOptions{Home: e.Home, StateRoot: e.StateRoot, ReaperExe: e.ReaperExe, WorkdirRoot: b.WorkdirRoot, Stop: e.stop}
		opts.Start = func(m *instance.Meta) (remote.Transport, error) {
			vm, id, err := e.acquireLease(ctx, b.Host, b.TTLSeconds, b.WaitSeconds)
			if err != nil {
				return nil, err
			}
			tr.vm, m.RemoteLease = vm, id
			return tr, nil
		}
		lease, ops, acquireErr := remote.Acquire(ctx, p, spec, name, opts)
		if acquireErr != nil {
			return 1, acquireErr
		}
		defer func() { err = errors.Join(err, lease.Release(ops)) }()
		tr.vm, base = lease.Meta.RemoteTarget, lease.Meta.RemoteDir
		snap.HeadSHA = lease.Meta.BaseSHA
	}
	stop := e.keepAlive(ctx, cancel, b, tr.vm)
	defer func() {
		stop()
		if cause := context.Cause(ctx); cause != nil && !errors.Is(err, cause) {
			err = errors.Join(err, cause)
		}
	}()
	if p.Instance == nil {
		if snap, err = remote.SyncCheckout(ctx, tr, p.Workspace, base, spec.Writable); err != nil {
			return 1, fmt.Errorf("sync checkout: %w", err)
		}
	}
	debugf := func(format string, args ...any) {
		if e.Debug {
			fmt.Fprintf(e.Stderr, "paddock: "+format+"\n", args...)
		}
	}
	code, err = remote.RunWorker(ctx, tr, p, base, name, remote.WorkerOptions{Stdin: e.Stdin, Stdout: e.Stdout, Stderr: e.Stderr, Getenv: e.Getenv, Debugf: debugf, CancelGrace: e.cancelGrace, StopGrace: e.stopGrace})
	if err != nil {
		return code, err
	}
	if err = remote.RunExports(ctx, tr, path.Join(base, "ws"), p, snap.HeadSHA); err != nil {
		return 1, err
	}
	return code, nil
}
