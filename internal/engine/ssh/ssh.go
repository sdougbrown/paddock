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
	"github.com/sdougbrown/paddock/internal/resolve"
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
	code, err = remote.RunWorker(ctx, tr, p, base, name, remote.WorkerOptions{Stdin: e.Stdin, Stdout: e.Stdout, Stderr: e.Stderr, Getenv: e.Getenv, CancelGrace: e.cancelGrace, StopGrace: e.stopGrace})
	if err != nil {
		return code, err
	}
	ws := path.Join(base, "ws")
	if dest := p.Remote.ExportPatch; dest != "" {
		if err = remote.ExportPatch(ctx, tr, ws, dest); err != nil {
			return 1, fmt.Errorf("export patch: %w", err)
		}
	}
	for _, x := range p.Remote.Exports {
		if err = remote.ExportPath(ctx, tr, ws, x.RemoteRel, x.LocalPath); err != nil {
			return 1, fmt.Errorf("export %s: %w", x.RemoteRel, err)
		}
	}
	return code, nil
}

func (e Engine) acquire(ctx context.Context, p *plan.Plan, tr remote.Transport, spec instance.Spec, name string) (*instance.Lease, instance.RuntimeOps, error) {
	var ops instance.RuntimeOps
	if e.StateRoot == "" {
		if e.Home == "" {
			home, err := os.UserHomeDir()
			if err != nil {
				return nil, ops, err
			}
			e.Home = home
		}
		e.StateRoot = resolve.StateRoot(e.Home)
	}
	snap, _, err := remote.ComputeSnapshot(p.Workspace)
	if err != nil {
		return nil, ops, err
	}
	ops.Start = func(_ string, m *instance.Meta) error {
		m.RemoteDir = path.Join(p.Remote.WorkdirRoot, "inst-"+name)
		m.RemoteTarget = tr.Target()
		m.SyncDigest = snap.Digest
		synced, err := remote.SyncCheckout(ctx, tr, p.Workspace, m.RemoteDir, spec.Writable)
		if err == nil && synced.Digest != snap.Digest {
			err = errors.New("workspace changed during sync")
		}
		if err != nil {
			return errors.Join(err, cleanup(tr, m.RemoteDir))
		}
		return nil
	}
	ops.Stop = func(m instance.Meta) error {
		if m.Engine != config.EngineSSH {
			return fmt.Errorf("not an ssh instance")
		}
		if len(m.Spec.Diff(spec)) > 0 {
			return e.stop(m)
		}
		return cleanup(tr, m.RemoteDir)
	}
	ops.OnIdle = func(m instance.Meta) error {
		ttl, err := time.ParseDuration(m.IdleTTL)
		if err != nil {
			return err
		}
		return runstage.SpawnIdleReaper(e.ReaperExe, e.StateRoot, m.Key, m.IdleGen, ttl)
	}
	ip := p.Instance
	lease, err := (instance.Store{StateRoot: e.StateRoot}).Acquire(ip.Key, spec, ip.IdleTTL, name, ops)
	if err != nil {
		return nil, ops, err
	}
	if !lease.Created && lease.Meta.SyncDigest != "" && lease.Meta.SyncDigest != snap.Digest {
		drift := &instance.IncompatibleError{Key: ip.Key, Diffs: []string{"workspace snapshot changed (refusing to resync beneath active readers)"}}
		return nil, ops, errors.Join(drift, lease.Release(ops))
	}
	return lease, ops, nil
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
