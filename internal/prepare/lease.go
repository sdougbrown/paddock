package prepare

import (
	"context"
	"errors"
	"path/filepath"

	"github.com/sdougbrown/paddock/internal/engine"
)

const (
	pending = "pending"
	active  = "active"
	closed  = "closed"
)

type leaseRecord struct {
	Phase, Engine, Watchdog string
	Generations             []string
	Build, Settled, Absent  bool
}

func (r leaseRecord) canClose() bool {
	return r.Phase == pending && r.Watchdog == "" || r.Settled && r.Absent
}

func (r leaseRecord) valid() bool {
	if r.Engine == "" || len(r.Generations) == 0 || r.Absent && !r.Settled || r.Settled && r.Watchdog == "" {
		return false
	}
	switch r.Phase {
	case pending:
		return true
	case active:
		return r.Watchdog != ""
	case closed:
		return r.Watchdog == "" || r.Settled && r.Absent
	}
	return false
}

// Lease protects exact generations and staging. The launcher owns the start
// gate and supplies settlement and positive backend absence for this runtime;
// a client PID, timeout or failed inspection is not absence.
type Lease struct {
	store Store
	id    string
}

func runtimeName(id string) string { return "paddock-prep-" + id }
func (l *Lease) Runtime() string   { return runtimeName(l.id) }

func (l *Lease) update(apply func(*leaseRecord) error) error {
	root, err := l.store.open()
	if err != nil {
		return err
	}
	defer root.Close()
	return l.store.transact(context.Background(), root, func(c *catalog) error {
		r, ok := c.Leases[l.id]
		if !ok || r.Phase == closed {
			return errors.New("prepared lease not open")
		}
		if err := apply(&r); err != nil {
			return err
		}
		c.Leases[l.id] = r
		return nil
	})
}

func (l *Lease) Stage() (string, error) {
	root, err := l.store.open()
	if err != nil {
		return "", err
	}
	defer root.Close()
	name := filepath.Join("staging", l.id)
	err = l.store.transact(context.Background(), root, func(c *catalog) error {
		r, ok := c.Leases[l.id]
		if !ok || r.Phase == closed {
			return errors.New("prepared lease not open")
		}
		if err := privateDir(root, name); err != nil {
			return err
		}
		return syncDir(root, "staging")
	})
	if err != nil {
		return "", err
	}
	return filepath.Join(l.store.path(), name), nil
}

// ClaimRuntime binds the exact pending lease before the watchdog sends ACK.
func ClaimRuntime(home, runtime, stage, name, owner string) (engine.RuntimeOwner, error) {
	l, err := (Store{Home: home}).OpenLease(runtime)
	if err != nil {
		return nil, err
	}
	if stage != filepath.Join(l.store.path(), "staging", l.id) || owner == "" {
		return nil, errors.New("invalid prepared runtime staging or owner")
	}
	if err = l.arm(owner, name); err != nil {
		return nil, err
	}
	return runtimeOwner{l, owner}, nil
}

type runtimeOwner struct {
	lease *Lease
	owner string
}

func (o runtimeOwner) Activate() error { return o.lease.activate(o.owner) }

// Complete commits both proofs together. The builder still owns build
// publication or failure, so the watchdog never waits on the key lock.
func (o runtimeOwner) Complete() error {
	return o.lease.update(func(r *leaseRecord) error {
		if r.Watchdog != o.owner || r.Settled {
			return errors.New("prepared runtime already completed or not owned")
		}
		r.Settled, r.Absent = true, true
		if !r.Build {
			r.Phase = closed
		}
		return nil
	})
}

// Arm records the watchdog identity for explicit store-level lifecycle callers.
func (l *Lease) Arm(owner string) error {
	return l.arm(owner, "")
}

func (l *Lease) arm(owner, name string) error {
	return l.update(func(r *leaseRecord) error {
		if owner == "" || r.Phase != pending || r.Watchdog != "" || (name != "" && r.Engine != name) {
			return errors.New("prepared lease cannot be armed")
		}
		r.Watchdog = owner
		return nil
	})
}

// Activate records an acknowledgement that the start client started.
func (l *Lease) Activate() error {
	return l.activate("")
}

func (l *Lease) activate(owner string) error {
	return l.update(func(r *leaseRecord) error {
		if r.Phase != pending || r.Watchdog == "" || r.Settled || (owner != "" && r.Watchdog != owner) {
			return errors.New("prepared lease cannot be activated")
		}
		r.Phase = active
		return nil
	})
}

func (l *Lease) Settle() error {
	return l.update(func(r *leaseRecord) error {
		if r.Watchdog == "" {
			return errors.New("prepared lease not armed")
		}
		r.Settled = true
		return nil
	})
}

func (l *Lease) ConfirmAbsent() error {
	return l.update(func(r *leaseRecord) error {
		if !r.Settled {
			return errors.New("prepared lease requires start client settlement before absence")
		}
		r.Absent = true
		return nil
	})
}

func (l *Lease) Close() error {
	return l.close(false)
}

func (l *Lease) Abort() error {
	return l.close(true)
}

func (l *Lease) close(unclaimedOnly bool) error {
	root, err := l.store.open()
	if err != nil {
		return err
	}
	defer root.Close()
	return l.store.transact(context.Background(), root, func(c *catalog) error {
		r, ok := c.Leases[l.id]
		if !ok || r.Phase == closed {
			return errCatalogUnchanged
		}
		if unclaimedOnly && (r.Watchdog != "" || r.Build) {
			return errCatalogUnchanged
		}
		if r.Build {
			return errors.New("prepared build lease closes at finalization")
		}
		if !r.canClose() {
			return errors.New("prepared lease requires proven settlement and absence")
		}
		r.Phase = closed
		c.Leases[l.id] = r
		return nil
	})
}
