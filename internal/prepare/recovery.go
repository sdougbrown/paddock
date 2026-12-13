package prepare

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

func inspect(ctx context.Context, root *os.Root, read func(*catalog) error) error {
	f, err := lock(ctx, root, "metadata")
	if err != nil {
		return err
	}
	defer f.Close()
	if err = syncDir(root, "."); err != nil {
		return err
	}
	c, err := readCatalog(root)
	if err != nil {
		return err
	}
	return read(c)
}

func checkBuildReady(ctx context.Context, root *os.Root, id string) error {
	return inspect(ctx, root, func(c *catalog) error {
		r := c.Leases[id]
		if !r.Build || r.Phase != active || !r.Absent {
			return errors.New("prepared build did not complete a verified runtime")
		}
		return nil
	})
}

// OpenLease restores a handle for a recorded runtime. All operations still
// check the current lease state under the catalog lock.
func (s Store) OpenLease(runtime string) (*Lease, error) {
	id, ok := strings.CutPrefix(runtime, runtimeName(""))
	if !ok || !hexName(id, 32) {
		return nil, errors.New("invalid prepared runtime name")
	}
	return &Lease{s, id}, nil
}

// The watchdog may finish after the builder dies. Never wait for a live
// publisher or take a key lock while holding the metadata lock.
func (s Store) retireInterrupted(ctx context.Context, root *os.Root) error {
	candidates := map[string]string{}
	if err := inspect(ctx, root, func(c *catalog) error {
		for id, g := range c.Generations {
			if g.Status == "building" && c.Leases[id].canClose() || g.Status == "candidate" && g.PublisherHold != "" {
				candidates[id] = g.Key
			}
		}
		return nil
	}); err != nil {
		return err
	}
	for id, key := range candidates {
		f, err := openLock(root, key)
		if err != nil {
			return err
		}
		err = unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if errors.Is(err, unix.EWOULDBLOCK) {
			f.Close()
			continue
		}
		if err == nil {
			err = s.transact(ctx, root, func(c *catalog) error {
				g, r := c.Generations[id], c.Leases[id]
				// The tool lock spans candidate creation through publication.
				// An unresolved setup still pins the candidate via its Tool
				// reference, independently of the publisher's temporary hold.
				if g.Key == key && g.Status == "candidate" && g.PublisherHold != "" {
					hold := c.Leases[g.PublisherHold]
					if hold.Phase != pending || hold.Build || hold.Watchdog != "" ||
						len(hold.Generations) != 1 || hold.Generations[0] != id {
						return errCatalogUnchanged
					}
					hold.Phase = closed
					c.Leases[g.PublisherHold] = hold
					g.PublisherHold = ""
					c.Generations[id] = g
					return nil
				}
				// A late watchdog claim and retirement serialize on the catalog lock.
				if g.Key != key || g.Status != "building" || !r.Build || r.Phase == closed ||
					len(r.Generations) != 1 || r.Generations[0] != id || !r.canClose() {
					return errCatalogUnchanged
				}
				g.Status, r.Phase = "failed", closed
				c.Generations[id], c.Leases[id] = g, r
				return nil
			})
		}
		f.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

func (s Store) failBuild(ctx context.Context, root *os.Root, id string) error {
	return s.transact(ctx, root, func(c *catalog) error {
		r, ok := c.Leases[id]
		if !ok || r.Phase == closed {
			return nil
		}
		g := c.Generations[id]
		if !r.Build || g.Status != "building" || !r.canClose() {
			return errors.New("prepared build retained: client settlement or runtime absence unproven")
		}
		g.Status, r.Phase = "failed", closed
		c.Generations[id], c.Leases[id] = g, r
		return nil
	})
}

func (s Store) flushGeneration(root *os.Root, name string) error {
	f, err := root.OpenFile(name, unix.O_DIRECTORY|unix.O_NOFOLLOW|os.O_RDONLY, 0)
	if err != nil {
		return errors.New("prepared output is not a directory")
	}
	defer f.Close()
	flush := s.syncOutput
	if flush == nil {
		flush = (*os.File).Sync
	}
	return flushTree(f, flush)
}

func flushTree(dir *os.File, flush func(*os.File) error) error {
	entries, err := dir.ReadDir(-1)
	if err != nil {
		return errors.New("prepared output is not traversable")
	}
	for _, entry := range entries {
		flags := unix.O_RDONLY | unix.O_NOFOLLOW | unix.O_NONBLOCK | unix.O_CLOEXEC
		if entry.IsDir() {
			flags |= unix.O_DIRECTORY
		} else if entry.Type()&fs.ModeType != 0 {
			return errors.New("prepared output is not a regular file or directory")
		}
		fd, err := unix.Openat(int(dir.Fd()), entry.Name(), flags, 0)
		if err != nil {
			return errors.New("prepared output could not be opened without following links")
		}
		child := os.NewFile(uintptr(fd), entry.Name())
		err = func() error {
			defer child.Close()
			var st unix.Stat_t
			if err := unix.Fstat(fd, &st); err != nil {
				return errors.New("prepared output is not inspectable")
			}
			if entry.IsDir() && st.Mode&unix.S_IFMT == unix.S_IFDIR {
				return flushTree(child, flush)
			}
			if st.Mode&unix.S_IFMT != unix.S_IFREG || st.Nlink != 1 {
				return errors.New("prepared output is not a singly linked regular file")
			}
			return flush(child)
		}()
		if err != nil {
			return err
		}
	}
	return flush(dir)
}
