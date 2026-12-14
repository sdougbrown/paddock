// Package ssh runs workers on an operator-selected SSH account.
package ssh

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path"
	"slices"
	"strings"
	"syscall"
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
	if o.Verify && p.Instance != nil {
		return 1, errors.New("--verify is not supported with --instance")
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
	id, err := runstage.NewRunName()
	if err != nil {
		return 1, err
	}
	tr := e.transport(p.Remote)
	h := host{Engine: e, tr: tr}
	if err = h.prepare(ctx, p); err != nil {
		return 1, err
	}
	spec.RemoteRuntime = h.runtime
	sigs := make(chan os.Signal, 4)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(sigs)
	p.Mounts = slices.Clone(p.Mounts)
	if len(p.Mounts) != 1 || p.Mounts[0].Host != p.Workspace {
		return 1, errors.New("ssh requires a single workspace mount")
	}
	if p.Tools != nil {
		if err = h.installTools(ctx, p, &p.Tools, "cache/tools", id+"-tools", id, sigs); err != nil {
			return 1, err
		}
		spec.ToolsHash = p.Tools.Hash
	}
	if p.AgentTools != nil {
		if err = h.installTools(ctx, p, &p.AgentTools, "cache/agent-tools", id+"-agent-tools", id, sigs); err != nil {
			return 1, err
		}
		spec.AgentToolsHash = p.AgentTools.Hash
	}
	base, name := path.Join(p.Remote.WorkdirRoot, id), id
	var sha string
	if p.Instance == nil {
		defer func() { err = errors.Join(err, cleanup(tr, base)) }()
		snap, errSync := remote.SyncCheckout(ctx, tr, p.Workspace, base, spec.Writable)
		if errSync != nil {
			return 1, fmt.Errorf("sync checkout: %w", errSync)
		}
		sha = snap.HeadSHA
		p.Mounts[0].Host = path.Join(base, "ws")
	} else {
		opts := remote.InstanceOptions{Home: e.Home, StateRoot: e.StateRoot, ReaperExe: e.ReaperExe, WorkdirRoot: p.Remote.WorkdirRoot, Stop: e.stop,
			Start: func(*instance.Meta) (remote.Transport, error) { return tr, nil },
			AfterSync: func(m *instance.Meta) error {
				m.Container = id
				p.Mounts[0].Host = path.Join(m.RemoteDir, "ws")
				return h.startHolder(ctx, p, m.RemoteDir, id)
			}}
		lease, ops, acquireErr := remote.Acquire(ctx, p, spec, id, opts)
		if acquireErr != nil {
			return 1, acquireErr
		}
		defer func() { err = errors.Join(err, lease.Release(ops)) }()
		base, name, sha = lease.Meta.RemoteDir, lease.Meta.Container, lease.Meta.BaseSHA
	}
	code, err = h.run(ctx, p, base, name, id, o.Verify, sigs)
	if err != nil {
		return code, err
	}
	exports := exportTransport{tr, &h, path.Join(base, "ws")}
	if err = remote.RunExports(ctx, exports, "/ws", p, sha); err != nil {
		return 1, err
	}
	return code, nil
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
	if m.Container != "" {
		if err := removeContainer(tr, s.RemoteRuntime, m.Container); err != nil {
			return err
		}
	}
	return cleanup(tr, m.RemoteDir)
}
