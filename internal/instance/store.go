package instance

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/sdougbrown/paddock/internal/config"
	"github.com/sdougbrown/paddock/internal/filelock"
)

type Meta struct {
	RemoteDir    string     `json:"remote_dir,omitempty"`
	RemoteTarget string     `json:"remote_target,omitempty"`
	RemoteLease  string     `json:"remote_lease,omitempty"`
	SyncDigest   string     `json:"sync_digest,omitempty"`
	BaseSHA      string     `json:"base_sha,omitempty"`
	Key          string     `json:"key"`
	Engine       string     `json:"engine"`
	Profile      string     `json:"profile"`
	Workspace    string     `json:"workspace"`
	Writable     bool       `json:"writable"`
	Spec         Spec       `json:"spec"`
	Fingerprint  string     `json:"fingerprint"`
	Container    string     `json:"container,omitempty"`
	IdleTTL      string     `json:"idle_ttl,omitempty"`
	CreatedAt    time.Time  `json:"created_at"`
	IdleSince    *time.Time `json:"idle_since,omitempty"`
	IdleGen      uint64     `json:"idle_gen,omitempty"`
}

type Status struct {
	Key           string     `json:"key"`
	Engine        string     `json:"engine"`
	Profile       string     `json:"profile"`
	Workspace     string     `json:"workspace"`
	Writable      bool       `json:"writable"`
	Container     string     `json:"container,omitempty"`
	ActiveWorkers int        `json:"active_workers"`
	IdleTTL       string     `json:"idle_ttl,omitempty"`
	CreatedAt     time.Time  `json:"created_at"`
	IdleSince     *time.Time `json:"idle_since,omitempty"`
}

type Store struct {
	StateRoot string
	Now       func() time.Time
}

func (s Store) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}
func (s Store) root() string { return filepath.Join(s.StateRoot, "instances") }

// Reap stops only the expired idle cycle that scheduled this timer.
func (s Store) Reap(key string, gen uint64, stopFn func(Meta) error) (bool, error) {
	lock, err := s.lock(key)
	if err != nil {
		return false, err
	}
	defer lock.Close()
	dir := filepath.Join(s.root(), key)
	m, err := readMeta(dir)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	live, err := workers(dir)
	if err != nil {
		return false, err
	}
	if len(live) > 0 || m.IdleSince == nil || m.IdleGen != gen {
		return false, nil
	}
	ttl, err := time.ParseDuration(m.IdleTTL)
	if err != nil || ttl <= 0 || s.now().Before(m.IdleSince.Add(ttl)) {
		return false, nil
	}
	if stopFn != nil {
		if err := stopFn(m); err != nil {
			return false, err
		}
	}
	if err := os.RemoveAll(dir); err != nil {
		return false, err
	}
	return true, nil
}

func (s Store) lock(key string) (*os.File, error) {
	if !config.ValidInstanceKey(key) {
		return nil, fmt.Errorf("invalid instance key %q", key)
	}
	if err := os.MkdirAll(s.root(), 0700); err != nil {
		return nil, err
	}
	return filelock.Acquire(filepath.Join(s.root(), key+".lock"))
}

func readMeta(dir string) (Meta, error) {
	var m Meta
	b, err := os.ReadFile(filepath.Join(dir, "meta.json"))
	if err != nil {
		return m, err
	}
	err = json.Unmarshal(b, &m)
	return m, err
}
func (m Meta) save(dir string) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return writeAtomic(dir, "meta.json", b)
}
func writeAtomic(dir, name string, data []byte) error {
	f, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), filepath.Join(dir, name))
}
func (m Meta) alive(n int, now time.Time) bool {
	ttl, _ := time.ParseDuration(m.IdleTTL)
	return n > 0 || m.IdleSince != nil && ttl > 0 && now.Before(m.IdleSince.Add(ttl))
}

// workers runs under the key lock. Only a held lease proves liveness;
// PID files can outlast a crashed worker.
func workers(dir string) ([]string, error) {
	root := filepath.Join(dir, "workers")
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	var live []string
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		path := filepath.Join(root, entry.Name())
		f, ok, err := filelock.TryAcquire(filepath.Join(path, "lease.lock"))
		if err != nil {
			return nil, err
		}
		if !ok {
			live = append(live, path)
			continue
		}
		f.Close()
		if err := os.RemoveAll(path); err != nil {
			return nil, err
		}
	}
	return live, nil
}

func (s Store) keys() ([]string, error) {
	entries, err := os.ReadDir(s.root())
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	var keys []string
	for _, e := range entries {
		if e.IsDir() && config.ValidInstanceKey(e.Name()) {
			keys = append(keys, e.Name())
		}
	}
	return keys, nil
}

func (s Store) List() ([]Status, error) {
	out := []Status{}
	keys, err := s.keys()
	if err != nil {
		return nil, err
	}
	for _, key := range keys {
		st, err := s.status(key)
		if err != nil {
			return nil, err
		}
		if st != nil {
			out = append(out, *st)
		}
	}
	return out, nil
}
func (s Store) status(key string) (*Status, error) {
	lock, err := s.lock(key)
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	dir := filepath.Join(s.root(), key)
	m, err := readMeta(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	live, err := workers(dir)
	if err != nil {
		return nil, err
	}
	if m.Container == "" && !m.alive(len(live), s.now()) {
		return nil, os.RemoveAll(dir)
	}
	return &Status{Key: key, Engine: m.Engine, Profile: m.Profile, Workspace: m.Workspace, Writable: m.Writable,
		Container: m.Container, ActiveWorkers: len(live), IdleTTL: m.IdleTTL, CreatedAt: m.CreatedAt, IdleSince: m.IdleSince}, nil
}

var errMissing = errors.New("instance not found")

func (s Store) Stop(key string, stopFn func(Meta, []int) error) error {
	lock, err := s.lock(key)
	if err != nil {
		return err
	}
	defer lock.Close()
	dir := filepath.Join(s.root(), key)
	m, err := readMeta(dir)
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%w: %q", errMissing, key)
	}
	if err != nil {
		return err
	}
	live, err := workers(dir)
	if err != nil {
		return err
	}
	var pids []int
	for _, path := range live {
		b, err := os.ReadFile(filepath.Join(path, "pid"))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
		if err != nil || pid <= 0 {
			return fmt.Errorf("invalid worker PID in %s", path)
		}
		pids = append(pids, pid)
	}
	if stopFn != nil {
		if err := stopFn(m, pids); err != nil {
			return err
		}
	}
	return os.RemoveAll(dir)
}

func (s Store) StopAll(stopFn func(Meta, []int) error) ([]string, error) {
	keys, err := s.keys()
	if err != nil {
		return nil, err
	}
	var stopped []string
	var errs []error
	for _, key := range keys {
		if err := s.Stop(key, stopFn); err != nil {
			if !errors.Is(err, errMissing) {
				errs = append(errs, err)
			}
			continue
		}
		stopped = append(stopped, key)
	}
	return stopped, errors.Join(errs...)
}
