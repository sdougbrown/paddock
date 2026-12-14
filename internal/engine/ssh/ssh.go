// Package ssh runs workers on an operator-selected SSH account.
package ssh

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
	"time"

	"github.com/sdougbrown/paddock/internal/config"
	"github.com/sdougbrown/paddock/internal/engine"
	"github.com/sdougbrown/paddock/internal/instance"
	"github.com/sdougbrown/paddock/internal/plan"
	"github.com/sdougbrown/paddock/internal/remote"

	"github.com/sdougbrown/paddock/internal/runstage"
)

type Engine struct {
	SSHBin, Home, StateRoot string
	Stdin                   *os.File
	Stdout, Stderr          io.Writer
	Debug                   bool
	Getenv                  func(string) string
	ReaperExe               string
	newTransport            func(*plan.RemotePlan) remote.Transport
	cancelGrace, stopGrace  time.Duration
}

func (e Engine) debugf(format string, args ...any) {
	if e.Debug {
		out := e.Stderr
		if out == nil {
			out = os.Stderr
		}
		fmt.Fprintf(out, "paddock: "+format+"\n", args...)
	}
}

func (e Engine) transport(r *plan.RemotePlan) remote.Transport {
	if e.newTransport != nil {
		return e.newTransport(r)
	}
	return remote.SSHTransport{Bin: e.SSHBin, Remote: r, Debugf: e.debugf}
}

func (e Engine) Run(ctx context.Context, p *plan.Plan, o engine.Options) (code int, err error) {
	if p.Engine != config.EngineSSH || p.Remote == nil || p.Remote.Host == "" || !path.IsAbs(p.Remote.WorkdirRoot) {
		return 1, errors.New("ssh requires an ssh plan with [remote] host and absolute workdir_root")
	}
	if o.Verify {
		return 1, errors.New("verify is not supported on ssh")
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
		return 1, errors.New("writable SSH instance requires instance.allow_shared_write")
	}
	engine.DefaultStreams(&e.Stdin, &e.Stdout, &e.Stderr)
	name, err := runstage.NewRunName()
	if err != nil {
		return 1, err
	}
	tr := e.transport(p.Remote)
	base := path.Join(p.Remote.WorkdirRoot, name)
	if p.Instance == nil {
		defer func() { err = errors.Join(err, cleanup(tr, base)) }()
		if _, err = remote.SyncCheckout(ctx, tr, p.Workspace, base, spec.Writable); err != nil {
			return 1, fmt.Errorf("sync checkout: %w", err)
		}
	} else {
		lease, ops, errAcquire := e.acquire(ctx, p, tr, spec, name)
		if errAcquire != nil {
			return 1, errAcquire
		}
		defer func() { err = errors.Join(err, lease.Release(ops)) }()
		base = lease.Meta.RemoteDir
	}
	code, err = remote.RunWorker(ctx, tr, p, base, name, remote.WorkerOptions{Stdin: e.Stdin, Stdout: e.Stdout, Stderr: e.Stderr, Getenv: e.Getenv, Debugf: e.debugf, CancelGrace: e.cancelGrace, StopGrace: e.stopGrace})
	if err != nil {
		return code, err
	}
	ws := path.Join(base, "ws")
	if err = remote.RunExports(ctx, tr, ws, p.Remote.ExportPatch, p.Remote.Exports); err != nil {
		return 1, err
	}
	return code, nil
}

func (e Engine) acquire(ctx context.Context, p *plan.Plan, tr remote.Transport, spec instance.Spec, name string) (*instance.Lease, instance.RuntimeOps, error) {
	o := remote.InstanceOptions{Home: e.Home, StateRoot: e.StateRoot, ReaperExe: e.ReaperExe, WorkdirRoot: p.Remote.WorkdirRoot, Start: func(*instance.Meta) (remote.Transport, error) { return tr, nil }}
	o.Stop = func(m instance.Meta) error {
		if m.Engine != config.EngineSSH {
			return fmt.Errorf("not an ssh instance")
		}
		if len(m.Spec.Diff(spec)) > 0 {
			return e.stop(m)
		}
		return cleanup(tr, m.RemoteDir)
	}
	return remote.Acquire(ctx, p, spec, name, o)
}

func cleanup(tr remote.Transport, dir string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return remote.CleanupRemoteDir(ctx, tr, dir)
}

func StopRemoteInstance(m instance.Meta) error { return (Engine{}).stop(m) }
func (e Engine) stop(m instance.Meta) error {
	s := m.Spec
	if m.Engine != config.EngineSSH || path.Dir(m.RemoteDir) != path.Clean(s.RemoteWorkdirRoot) || !strings.HasPrefix(path.Base(m.RemoteDir), "inst-paddock-") {
		return errors.New("invalid ssh instance metadata")
	}
	tr := e.transport(&plan.RemotePlan{Host: m.RemoteTarget, Port: s.RemotePort, IdentityFile: s.RemoteIdentityFile, SSHOptions: s.RemoteSSHOptions})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := remote.StopWorkers(ctx, tr, m.RemoteDir); err != nil {
		return err
	}
	return cleanup(tr, m.RemoteDir)
}
