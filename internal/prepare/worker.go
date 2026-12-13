package prepare

import (
	"context"
	"errors"
	"path"
	"path/filepath"
	"strings"

	"github.com/sdougbrown/paddock/internal/config"
	"github.com/sdougbrown/paddock/internal/engine"
	"github.com/sdougbrown/paddock/internal/plan"
	"github.com/sdougbrown/paddock/internal/resolve"
	"github.com/sdougbrown/paddock/internal/runstage"
)

// Run provisions a previously authorized resolution and runs its worker. It
// never falls back to an unprepared run, and never reads the worker's secrets.
func (b Builder) Run(ctx context.Context, r *resolve.Resolution) (int, error) {
	if r == nil || r.Plan == nil {
		return 1, errors.New("prepared worker requires an authorized resolution")
	}
	if err := runstage.CheckWorkerPlan(b.Store.Home, r.Plan); err != nil {
		return 1, err
	}
	built, err := b.Prepare(ctx, r.Review, false)
	if err != nil {
		return 1, errors.Join(err, built.Close())
	}
	worker, err := b.Store.pinWorker(ctx, built)
	// Keep the input pins until the exact worker pin commits, never re-look up
	// current pointers after a concurrent refresh.
	if err = errors.Join(err, built.Close()); err != nil {
		if worker.Lease != nil {
			err = errors.Join(err, worker.Lease.Abort())
		}
		return 1, err
	}
	code, err := b.Runtime.Run(ctx, r.Plan, engine.Options{Worker: &worker})
	return code, errors.Join(err, worker.Lease.Abort())
}

func (s Store) pinWorker(ctx context.Context, built Prepared) (engine.Worker, error) {
	root, err := s.open()
	if err != nil {
		return engine.Worker{}, err
	}
	defer root.Close()
	w := engine.Worker{Image: built.image}
	id := randomID()
	err = s.transact(ctx, root, func(c *catalog) error {
		lease := leaseRecord{Phase: pending, Engine: config.EnginePodman}
		for _, selected := range []struct {
			id   string
			pin  *Lease
			kind Kind
		}{{built.Tools.ID, built.ToolsLease, Tools}, {built.Dependencies.ID, built.DependenciesLease, Dependencies}} {
			if selected.id == "" && selected.pin == nil {
				continue
			}
			if selected.pin == nil || selected.pin.store.path() != s.path() {
				return errors.New("prepared worker is missing an input pin")
			}
			pin := c.Leases[selected.pin.id]
			g := c.Generations[selected.id]
			if pin.Phase != pending || pin.Build || pin.Watchdog != "" || pin.Engine != lease.Engine || len(pin.Generations) != 1 || pin.Generations[0] != selected.id || g.Status != "ready" || g.Kind != selected.kind {
				return errors.New("prepared worker input pin does not protect its selected generation")
			}
			for field, value := range map[string]string{"engine": lease.Engine, "image": w.Image.ID, "os": w.Image.OS, "arch": w.Image.Arch, "abi": w.Image.ABI} {
				if g.Facets[field] != checksum([]byte(value)) {
					return errors.New("prepared generation does not match worker image or runtime")
				}
			}
			gen := s.generation(selected.id, g)
			output := filepath.Join(g.dir(gen.ID), "output")
			if info, err := root.Lstat(output); err != nil || !info.IsDir() {
				return errors.New("prepared worker output missing or unsafe")
			}
			mount := plan.Mount{Host: gen.Host, Guest: gen.Guest, ReadOnly: true}
			if err := mount.Check(); err != nil {
				return err
			}
			w.Mounts = append(w.Mounts, mount)
			if selected.kind == Tools {
				if len(gen.Bins) == 0 {
					return errors.New("prepared tools have no validated bin paths")
				}
				for _, bin := range gen.Bins {
					rel, inside := strings.CutPrefix(bin, gen.Guest+"/")
					if !inside || rel == "" || path.Clean(bin) != bin || strings.ContainsAny(bin, ":\x00") {
						return errors.New("prepared bin path is outside its generation")
					}
					dir := output
					for part := range strings.SplitSeq(rel, "/") {
						dir = filepath.Join(dir, part)
						if info, err := root.Lstat(dir); err != nil || !info.IsDir() {
							return errors.New("prepared bin path is missing or unsafe")
						}
					}
				}
				w.BinPaths = gen.Bins
			} else {
				if g.Tool != built.Tools.ID {
					return errors.New("prepared dependencies do not match the selected tools")
				}
				w.Dependencies = gen.Guest
			}
			lease.Generations = append(lease.Generations, gen.ID)
		}
		if len(lease.Generations) == 0 {
			return errors.New("prepared worker has no generations")
		}
		c.Leases[id] = lease
		return nil
	})
	if err == nil || errors.Is(err, ErrCommitUncertain) {
		w.Lease = &Lease{s, id}
	}
	return w, err
}
