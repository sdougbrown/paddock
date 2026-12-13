package prepare

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"time"

	"github.com/sdougbrown/paddock/internal/resolve"
	"golang.org/x/sys/unix"
)

var ErrMiss = errors.New("prepared generation not found")
var ErrCommitUncertain = errors.New("prepared catalog update is visible but durability is unconfirmed")
var errCatalogUnchanged = errors.New("prepared catalog unchanged")

type Store struct {
	Home        string
	syncOutput  func(*os.File) error
	afterRename func(*os.Root) error
}

type Generation struct {
	ID, Host, Guest string
	Bins            []string
}

type generationRecord struct {
	Kind          Kind
	Key           string
	Facets        map[string]string
	Tool          string
	PublisherHold string `json:",omitempty"`
	Status        string
	Bins          []string
}

type catalog struct {
	Version     int
	Current     map[string]string
	Generations map[string]generationRecord
	Leases      map[string]leaseRecord
}

func (s Store) path() string                    { return resolve.PreparedRoot(s.Home) }
func (g generationRecord) dir(id string) string { return filepath.Join(string(g.Kind), id) }
func (s Store) generation(id string, g generationRecord) Generation {
	return Generation{id, filepath.Join(s.path(), g.dir(id), "output"), preparedRoot + id, slices.Clone(g.Bins)}
}

func (s Store) open() (*os.Root, error) {
	reserved, err := resolve.ReservePreparedRoot(s.Home)
	if err != nil {
		return nil, err
	}
	cache := resolve.CacheRoot(s.Home)
	parent, err := os.OpenRoot(cache)
	if err != nil {
		return nil, err
	}
	defer parent.Close()
	root, err := os.OpenRoot(reserved)
	if err != nil {
		return nil, err
	}
	for _, dir := range []string{"locks", "staging", string(Tools), string(Dependencies)} {
		if err = privateDir(root, dir); err != nil {
			root.Close()
			return nil, err
		}
	}
	if err = errors.Join(syncDir(root, "."), syncDir(parent, ".")); err != nil {
		root.Close()
		return nil, err
	}
	return root, nil
}

func privateDir(root *os.Root, name string) error {
	if err := root.Mkdir(name, 0700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	info, err := root.Lstat(name)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode() != fs.ModeDir|0700 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
		return errors.New("prepared store requires private operator-owned directories")
	}
	return nil
}

func openLock(root *os.Root, name string) (*os.File, error) {
	return privateFile(root, filepath.Join("locks", name), os.O_RDWR|os.O_CREATE)
}

func lock(ctx context.Context, root *os.Root, name string) (*os.File, error) {
	// A stalled catalog writer must not trap watchdog activation or cleanup
	// after cancellation. Build locks, unlike metadata, span entire installs.
	if name == "metadata" {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
	}
	f, err := openLock(root, name)
	if err != nil {
		return nil, err
	}
	for {
		if err = ctx.Err(); err != nil {
			break
		}
		err = unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			return f, nil
		}
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EINTR) {
			break
		}
		select {
		case <-ctx.Done():
		case <-time.After(20 * time.Millisecond):
		}
	}
	f.Close()
	return nil, err
}

func privateFile(root *os.Root, name string, flags int) (*os.File, error) {
	f, err := root.OpenFile(name, flags|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0600)
	if err != nil {
		return nil, err
	}
	var st unix.Stat_t
	if err = unix.Fstat(int(f.Fd()), &st); err != nil || st.Mode&0177777 != unix.S_IFREG|0600 || st.Uid != uint32(os.Geteuid()) || st.Nlink != 1 {
		f.Close()
		return nil, errors.New("prepared store requires singly linked private operator records")
	}
	return f, nil
}

func syncDir(root *os.Root, dir string) error {
	f, err := root.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

func randomID() string { var b [16]byte; rand.Read(b[:]); return hex.EncodeToString(b[:]) }

func readCatalog(root *os.Root) (*catalog, error) {
	f, err := privateFile(root, "catalog.json", os.O_RDONLY)
	if errors.Is(err, fs.ErrNotExist) {
		return &catalog{layoutVersion, map[string]string{}, map[string]generationRecord{}, map[string]leaseRecord{}}, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var c catalog
	decoder := json.NewDecoder(f)
	decoder.DisallowUnknownFields()
	if err = decoder.Decode(&c); err != nil || decoder.Decode(new(any)) != io.EOF || !c.valid() {
		return nil, errors.New("invalid prepared store catalog; no changes made")
	}
	return &c, nil
}

func (c *catalog) valid() bool {
	if c.Version != layoutVersion || c.Current == nil || c.Generations == nil || c.Leases == nil {
		return false
	}
	for id, g := range c.Generations {
		if !hexName(id, 32) || (g.Kind != Tools && g.Kind != Dependencies) || !hexName(g.Key, 64) {
			return false
		}
		switch g.Status {
		case "building", "candidate", "ready", "failed", "deleting":
		default:
			return false
		}
		if g.Tool != "" && (g.Kind != Dependencies || c.Generations[g.Tool].Kind != Tools) {
			return false
		}
	}
	for key, id := range c.Current {
		if g := c.Generations[id]; g.Status != "ready" || g.Key != key {
			return false
		}
	}
	for id, l := range c.Leases {
		if !hexName(id, 32) || !l.valid() {
			return false
		}
		for _, gen := range l.Generations {
			if g := c.Generations[gen]; l.Phase != closed && (g.Status == "" || g.Status == "deleting") {
				return false
			}
		}
	}
	return true
}

// transact is the sole writer of references and current pointers. Destructive
// work first commits a tombstone; physical removal never holds this lock.
func (s Store) transact(ctx context.Context, root *os.Root, fn func(*catalog) error) error {
	f, err := lock(ctx, root, "metadata")
	if err != nil {
		return err
	}
	defer f.Close()
	// A rename by an earlier writer may be visible but not yet durable.
	// Establish a barrier before using that catalog to grant access or delete.
	if err = syncDir(root, "."); err != nil {
		return err
	}
	c, err := readCatalog(root)
	if err != nil {
		return err
	}
	if err = fn(c); err != nil {
		if errors.Is(err, errCatalogUnchanged) {
			return nil
		}
		return err
	}
	b, err := json.Marshal(c)
	if err != nil {
		return err
	}
	name := ".catalog-" + randomID()
	tmp, err := privateFile(root, name, os.O_WRONLY|os.O_CREATE|os.O_EXCL)
	if err != nil {
		return err
	}
	defer root.Remove(name)
	_, err = tmp.Write(b)
	if err == nil {
		err = tmp.Sync()
	}
	err = errors.Join(err, tmp.Close())
	if err != nil {
		return err
	}
	if err = root.Rename(name, "catalog.json"); err != nil {
		return err
	}
	if s.afterRename != nil {
		err = s.afterRename(root)
	} else {
		err = syncDir(root, ".")
	}
	if err != nil {
		return errors.Join(ErrCommitUncertain, err)
	}
	return nil
}

// Acquire checks all keys and pins their exact generations in one transaction.
// On ErrCommitUncertain, a returned lease must not be launched; the caller
// owns its release, even though the acquisition was not confirmed durable.
func (s Store) Acquire(engine string, keys ...Key) ([]Generation, *Lease, error) {
	root, err := s.open()
	if err != nil {
		return nil, nil, err
	}
	defer root.Close()
	return s.acquire(context.Background(), root, engine, keys)
}

func (s Store) acquire(ctx context.Context, root *os.Root, engine string, keys []Key) ([]Generation, *Lease, error) {
	if engine == "" || len(keys) == 0 {
		return nil, nil, errors.New("acquisition requires engine and generations")
	}
	id := randomID()
	var gens []Generation
	err := s.transact(ctx, root, func(c *catalog) error {
		l := leaseRecord{Phase: pending, Engine: engine}
		for _, key := range keys {
			gen := c.Current[key.sum]
			if gen == "" {
				return ErrMiss
			}
			g := c.Generations[gen]
			info, err := root.Lstat(filepath.Join(g.dir(gen), "output"))
			if err != nil || !info.IsDir() {
				return errors.New("prepared generation output missing or unsafe")
			}
			l.Generations = append(l.Generations, gen)
			gens = append(gens, s.generation(gen, g))
		}
		c.Leases[id] = l
		return nil
	})
	if err != nil && !errors.Is(err, ErrCommitUncertain) {
		return nil, nil, err
	}
	return gens, &Lease{s, id}, err
}

// Ensure serializes same-key builds. It hands back a separate pending usage
// lease atomically with publication, so GC cannot win in the handoff gap.
// A lease returned with ErrCommitUncertain has the same release rule as Acquire.
func (s Store) Ensure(ctx context.Context, key Key, refresh bool, engine string, build func(Generation, *Lease) ([]string, error)) (Generation, *Lease, error) {
	return s.ensure(ctx, key, refresh, engine, nil, build)
}

// A paired refresh holds the tool lock through setup. Only the dependency
// commit can make the validated candidate and its matching output current.
type pairedRefresh struct {
	lock *os.File
	tool string
}

func (s Store) ensure(ctx context.Context, key Key, refresh bool, engine string, pair *pairedRefresh, build func(Generation, *Lease) ([]string, error)) (Generation, *Lease, error) {
	if !hexName(key.sum, 64) || engine == "" || build == nil {
		return Generation{}, nil, errors.New("invalid prepared build request")
	}
	root, err := s.open()
	if err != nil {
		return Generation{}, nil, err
	}
	defer root.Close()
	f, err := lock(ctx, root, key.sum)
	if err != nil {
		return Generation{}, nil, err
	}
	if pair != nil && key.kind == Tools {
		pair.lock = f
	} else {
		defer f.Close()
	}
	if !refresh {
		gs, l, err := s.acquire(ctx, root, engine, []Key{key})
		if l != nil {
			return gs[0], l, err
		}
		if !errors.Is(err, ErrMiss) {
			return Generation{}, nil, err
		}
	}
	id, usage := randomID(), randomID()
	g := generationRecord{Kind: key.kind, Key: key.sum, Facets: key.facets, Tool: key.tool, Status: "building"}
	l := &Lease{s, id}
	err = s.transact(ctx, root, func(c *catalog) error {
		if refresh {
			for _, allocated := range c.Generations {
				tool := c.Generations[allocated.Tool]
				if allocated.Status == "building" && (allocated.Key == key.sum || tool.Status == "candidate" && tool.Key == key.sum) {
					return errors.New("prepared refresh blocked by unresolved build")
				}
			}
		}
		if g.Tool != "" {
			tool := c.Generations[g.Tool]
			if tool.Kind != Tools || (pair == nil && tool.Status != "ready") ||
				(pair != nil && (pair.tool != g.Tool || tool.Status != "candidate")) {
				return ErrMiss
			}
		}
		c.Generations[id] = g
		c.Leases[id] = leaseRecord{Phase: pending, Engine: engine, Generations: []string{id}, Build: true}
		return nil
	})
	if err != nil {
		if errors.Is(err, ErrCommitUncertain) {
			return Generation{}, nil, errors.Join(err, s.failBuild(context.Background(), root, id))
		}
		return Generation{}, nil, err
	}
	gen := s.generation(id, g)
	bins, buildErr := func() ([]string, error) {
		dir := g.dir(id)
		if err := root.Mkdir(dir, 0700); err != nil {
			return nil, err
		}
		if err := root.Mkdir(filepath.Join(dir, "output"), 0700); err != nil {
			return nil, err
		}
		if err := errors.Join(syncDir(root, dir), syncDir(root, string(key.kind))); err != nil {
			return nil, err
		}
		return build(gen, l)
	}()
	if buildErr == nil {
		if err = checkBuildReady(ctx, root, id); err != nil {
			buildErr = err
		} else {
			buildErr = s.flushGeneration(root, filepath.Join(g.dir(id), "output"))
		}
	}
	err = s.transact(context.Background(), root, func(c *catalog) error {
		lr := c.Leases[id]
		if !lr.canClose() {
			return errors.New("prepared build retained: client settlement or runtime absence unproven")
		}
		ok := buildErr == nil && lr.Phase == active && lr.Absent
		if ok {
			g.Status, g.Bins = "ready", slices.Clone(bins)
			if pair != nil && key.kind == Tools {
				g.Status, g.PublisherHold, pair.tool = "candidate", usage, id
			} else {
				if pair != nil {
					tool := c.Generations[pair.tool]
					if tool.Status != "candidate" || pair.tool != g.Tool {
						return errors.New("prepared tool candidate changed during setup")
					}
					tool.Status, tool.PublisherHold = "ready", ""
					c.Generations[pair.tool], c.Current[tool.Key] = tool, pair.tool
				}
				c.Current[key.sum] = id
			}
			c.Leases[usage] = leaseRecord{Phase: pending, Engine: engine, Generations: []string{id}}
		} else {
			g.Status = "failed"
			if buildErr == nil {
				buildErr = errors.New("prepared build did not complete a verified runtime")
			}
		}
		c.Generations[id] = g
		lr.Phase = closed
		c.Leases[id] = lr
		return nil
	})
	if (g.Status == "ready" || g.Status == "candidate") && errors.Is(err, ErrCommitUncertain) {
		return s.generation(id, g), &Lease{s, usage}, err
	}
	if err = errors.Join(buildErr, err); err != nil {
		return Generation{}, nil, err
	}
	return s.generation(id, g), &Lease{s, usage}, nil
}

type Collection struct{ Removed, Kept []string }

func (s Store) Collect(ctx context.Context) (Collection, error) {
	root, err := s.open()
	if err != nil {
		return Collection{}, err
	}
	defer root.Close()
	f, err := lock(ctx, root, "collect")
	if err != nil {
		return Collection{}, err
	}
	defer f.Close()
	report := Collection{}
	if err := s.retireInterrupted(ctx, root); err != nil {
		return report, err
	}
	// Remove closed staging before dropping records that identify it.
	var ids []string
	if err = s.transact(ctx, root, func(c *catalog) error {
		for id, l := range c.Leases {
			if l.Phase == closed {
				ids = append(ids, id)
			} else {
				report.Kept = append(report.Kept, fmt.Sprintf("%s: %s lease; %s", runtimeName(id), l.Phase, l.reason()))
			}
		}
		return nil
	}); err != nil {
		return report, err
	}
	for _, id := range ids {
		if err = root.RemoveAll(filepath.Join("staging", id)); err != nil {
			return report, err
		}
	}
	if err = syncDir(root, "staging"); err != nil {
		return report, err
	}
	if err = s.transact(ctx, root, func(c *catalog) error {
		for _, id := range ids {
			delete(c.Leases, id)
		}
		return nil
	}); err != nil {
		return report, err
	}
	for _, kind := range []Kind{Dependencies, Tools} {
		remove := map[string]generationRecord{}
		if err = s.transact(ctx, root, func(c *catalog) error {
			pins := c.retention()
			for id, g := range c.Generations {
				if g.Kind != kind {
					continue
				}
				if reason := pins[id]; reason != "" {
					report.Kept = append(report.Kept, id+": "+reason)
					continue
				}
				g.Status = "deleting"
				c.Generations[id] = g
				remove[id] = g
				if c.Current[g.Key] == id {
					delete(c.Current, g.Key)
				}
			}
			return nil
		}); err != nil {
			return report, err
		}
		for id, g := range remove {
			if err = root.RemoveAll(g.dir(id)); err != nil {
				return report, err
			}
		}
		if err = syncDir(root, string(kind)); err != nil {
			return report, err
		}
		if err = s.transact(ctx, root, func(c *catalog) error {
			for id := range remove {
				delete(c.Generations, id)
				report.Removed = append(report.Removed, id)
			}
			return nil
		}); err != nil {
			return report, err
		}
	}
	slices.Sort(report.Removed)
	slices.Sort(report.Kept)
	return report, nil
}
