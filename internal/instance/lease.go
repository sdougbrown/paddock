package instance

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/sdougbrown/paddock/internal/filelock"
)

// RuntimeOps callbacks run under the key lock.
type RuntimeOps struct {
	IsAlive func(Meta) bool
	Start   func(string, *Meta) error
	Stop    func(Meta) error
	OnIdle  func(Meta) error
}

type Lease struct {
	Key, WorkerID, WorkerDir, InstDir string
	Meta                              Meta
	Created                           bool
	store                             Store
	file                              *os.File
	once                              sync.Once
	err                               error
}

func (s Store) Acquire(key string, spec Spec, idleTTL, workerID string, ops RuntimeOps) (*Lease, error) {
	if !filepath.IsLocal(workerID) || filepath.Base(workerID) != workerID || workerID == "." {
		return nil, fmt.Errorf("invalid worker ID %q", workerID)
	}
	lock, err := s.lock(key)
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	dir := filepath.Join(s.root(), key)
	m, err := readMeta(dir)
	cold := errors.Is(err, os.ErrNotExist)
	if !cold {
		if err != nil {
			return nil, err
		}
		live, err := workers(dir)
		if err != nil {
			return nil, err
		}
		alive := m.alive(len(live), s.now())
		if ops.IsAlive != nil {
			alive = alive && ops.IsAlive(m)
		}
		if !alive {
			if ops.Stop != nil {
				_ = ops.Stop(m)
			}
			cold = true
		} else {
			if d := m.Spec.Diff(spec); len(d) > 0 {
				return nil, &IncompatibleError{key, d}
			}
			m.IdleSince = nil
			m.IdleGen++
		}
	}
	if cold {
		// Discard partial state left by a crash before metadata publication.
		if err := os.RemoveAll(dir); err != nil {
			return nil, err
		}
		if err := os.MkdirAll(filepath.Join(dir, "workers"), 0700); err != nil {
			return nil, err
		}
		m = Meta{Key: key, Engine: spec.Engine, Profile: spec.Profile, Workspace: spec.Workspace, Writable: spec.Writable, Spec: spec, Fingerprint: spec.Fingerprint(), IdleTTL: idleTTL, CreatedAt: s.now()}
		if ops.Start != nil {
			if err := ops.Start(dir, &m); err != nil {
				os.RemoveAll(dir)
				return nil, err
			}
		}
	}
	l := &Lease{Key: key, WorkerID: workerID, WorkerDir: filepath.Join(dir, "workers", workerID), InstDir: dir, Meta: m, Created: cold, store: s}
	if err := l.register(); err != nil {
		if cold {
			if ops.Stop != nil {
				_ = ops.Stop(m)
			}
			os.RemoveAll(dir)
		}
		return nil, err
	}
	return l, nil
}

func (l *Lease) register() error {
	if err := os.Mkdir(l.WorkerDir, 0700); err != nil {
		return err
	}
	f, err := filelock.Acquire(filepath.Join(l.WorkerDir, "lease.lock"))
	if err == nil {
		if err = l.Meta.save(l.InstDir); err == nil {
			l.file = f
			return nil
		}
		f.Close()
	}
	os.RemoveAll(l.WorkerDir)
	return err
}

// Stop may have removed this instance and another run reused its key.
func (l *Lease) current() (bool, error) {
	info, err := os.Stat(filepath.Join(l.WorkerDir, "lease.lock"))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	own, err := l.file.Stat()
	if err != nil {
		return false, err
	}
	return os.SameFile(info, own), nil
}
func (l *Lease) WritePID(pid int) error {
	lock, err := l.store.lock(l.Key)
	if err != nil {
		return err
	}
	defer lock.Close()
	ok, err := l.current()
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("instance %q stopped", l.Key)
	}
	return writeAtomic(l.WorkerDir, "pid", []byte(strconv.Itoa(pid)))
}
func (l *Lease) Release(ops RuntimeOps) error {
	l.once.Do(func() { l.err = l.release(ops) })
	return l.err
}
func (l *Lease) release(ops RuntimeOps) error {
	lock, err := l.store.lock(l.Key)
	if err != nil {
		l.file.Close()
		return err
	}
	defer lock.Close()
	ok, err := l.current()
	l.file.Close()
	if err != nil || !ok {
		return err
	}
	if err := os.RemoveAll(l.WorkerDir); err != nil {
		return err
	}
	live, err := workers(l.InstDir)
	if err != nil || len(live) > 0 {
		return err
	}
	m, err := readMeta(l.InstDir)
	if err != nil {
		return err
	}
	ttl, _ := time.ParseDuration(m.IdleTTL)
	if ttl <= 0 {
		if ops.Stop != nil {
			if err := ops.Stop(m); err != nil {
				return err
			}
		}
		return os.RemoveAll(l.InstDir)
	}
	now := l.store.now()
	m.IdleSince = &now
	m.IdleGen++
	if err := m.save(l.InstDir); err != nil {
		return err
	}
	if ops.OnIdle != nil {
		return ops.OnIdle(m)
	}
	return nil
}
