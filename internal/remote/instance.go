package remote

import (
	"context"
	"errors"
	"os"
	"path"
	"time"

	"github.com/sdougbrown/paddock/internal/instance"
	"github.com/sdougbrown/paddock/internal/plan"
	"github.com/sdougbrown/paddock/internal/resolve"
	"github.com/sdougbrown/paddock/internal/runstage"
)

type InstanceOptions struct {
	Home, StateRoot, ReaperExe, WorkdirRoot string
	Start                                   func(*instance.Meta) (Transport, error)
	AfterSync                               func(*instance.Meta) error
	Stop                                    func(instance.Meta) error
}

func Acquire(ctx context.Context, p *plan.Plan, spec instance.Spec, name string, o InstanceOptions) (*instance.Lease, instance.RuntimeOps, error) {
	ops := instance.RuntimeOps{Stop: o.Stop}
	home, stateRoot := o.Home, o.StateRoot
	if stateRoot == "" {
		if home == "" {
			dir, err := os.UserHomeDir()
			if err != nil {
				return nil, ops, err
			}
			home = dir
		}
		stateRoot = resolve.StateRoot(home)
	}
	snap, err := ComputeSnapshot(p.Workspace)
	if err != nil {
		return nil, ops, err
	}
	ops.Start = func(_ string, m *instance.Meta) error {
		m.RemoteDir = path.Join(o.WorkdirRoot, "inst-"+name)
		tr, err := o.Start(m)
		if err != nil {
			return err
		}
		m.RemoteTarget = tr.Target()
		m.SyncDigest = snap.Info.Digest
		m.BaseSHA = snap.Info.HeadSHA
		if err := SyncSnapshot(ctx, tr, p.Workspace, m.RemoteDir, spec.Writable, snap); err != nil {
			return errors.Join(err, ops.Stop(*m))
		}
		if o.AfterSync != nil {
			if err := o.AfterSync(m); err != nil {
				return errors.Join(err, ops.Stop(*m))
			}
		}
		return nil
	}
	ops.OnIdle = func(m instance.Meta) error {
		ttl, err := time.ParseDuration(m.IdleTTL)
		if err != nil {
			return err
		}
		return runstage.SpawnIdleReaper(o.ReaperExe, stateRoot, m.Key, m.IdleGen, ttl)
	}
	ip := p.Instance
	lease, err := (instance.Store{StateRoot: stateRoot}).Acquire(ip.Key, spec, ip.IdleTTL, name, ops)
	if err != nil {
		return nil, ops, err
	}
	if !lease.Created && lease.Meta.SyncDigest != "" && lease.Meta.SyncDigest != snap.Info.Digest {
		drift := &instance.IncompatibleError{Key: ip.Key, Diffs: []string{"workspace snapshot changed (refusing to resync beneath active readers)"}}
		return nil, ops, errors.Join(drift, lease.Release(ops))
	}
	return lease, ops, nil
}
