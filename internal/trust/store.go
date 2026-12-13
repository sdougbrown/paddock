package trust

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/sdougbrown/paddock/internal/config"
	"github.com/sdougbrown/paddock/internal/plan"
	"github.com/sdougbrown/paddock/internal/resolve"
	"golang.org/x/sys/unix"
)

const maxRecordBytes = 8 << 20

// Store owns one latest grant or tombstone per checkout and effective profile.
type Store struct{ Root string }
type Grant struct {
	Digest  string            `json:"digest,omitempty"`
	Summary plan.Project      `json:"summary,omitempty"`
	Facets  map[string]string `json:"facets,omitempty"`
	Revoked bool              `json:"revoked,omitempty"`
}

func (g *Grant) Status(review *resolve.Review) string {
	switch {
	case g == nil:
		return "missing"
	case g.Revoked:
		return "revoked"
	case g.Digest == review.Digest() && review.BlockedReason() == "":
		return "current"
	default:
		return "stale"
	}
}

func (s Store) Inspect(key string) (*Grant, error) {
	dir, err := s.open(false)
	if errors.Is(err, unix.ENOENT) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	return readGrant(dir, key)
}

// Approve checks exactly what was reviewed, then rechecks under the update
// lock. A refused digest or blocked review never creates state.
func (s Store) Approve(ctx context.Context, review *resolve.Review, expected string, fresh func() (*resolve.Review, error)) error {
	if !config.ValidDigest(expected) || expected != review.Digest() {
		return errors.New("approval requires the exact current review digest; run paddock trust review")
	}
	if reason := review.BlockedReason(); reason != "" {
		return fmt.Errorf("project approval blocked: %s", reason)
	}
	verify := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		latest, err := fresh()
		if err != nil {
			return err
		}
		return review.Revalidate(latest)
	}
	if err := verify(); err != nil {
		return err
	}
	return s.update(ctx, review.Key(), Grant{Digest: review.Digest(), Summary: review.Summary(), Facets: review.Facets()}, verify)
}

func (s Store) Revoke(ctx context.Context, key string) error {
	return s.update(ctx, key, Grant{Revoked: true}, nil)
}

// Authorize excludes competing grant/revoke updates through the caller's
// authorization callback. The callback may seal inputs, but must not wait
// for a worker or reacquire this lock.
func (s Store) Authorize(ctx context.Context, review *resolve.Review, fresh func() (*resolve.Review, error), accept func() error) error {
	dir, err := s.open(false)
	if errors.Is(err, unix.ENOENT) {
		return refusal("missing")
	}
	if err != nil {
		return err
	}
	defer dir.Close()
	lock, err := locked(ctx, dir, false)
	if errors.Is(err, unix.ENOENT) {
		grant, err := readGrant(dir, review.Key())
		if err != nil {
			return err
		}
		if grant != nil {
			return errors.New("trust: missing lock for existing grant")
		}
		return refusal("missing")
	}
	if err != nil {
		return err
	}
	defer lock.Close()
	grant, err := readGrant(dir, review.Key())
	if err != nil {
		return err
	}
	if status := grant.Status(review); status != "current" {
		return refusal(status)
	}
	latest, err := fresh()
	if err != nil {
		return err
	}
	if err := review.Revalidate(latest); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return accept()
}

func refusal(status string) error {
	return fmt.Errorf("project consent is %s; run paddock trust review and approve the exact digest", status)
}

func (s Store) open(create bool) (*os.File, error) {
	// The resolver supplies the canonical home prefix. Walk the complete path
	// without symlinks, checking the home and descendants before any creation.
	if !filepath.IsAbs(s.Root) || filepath.Clean(s.Root) != s.Root {
		return nil, errors.New("trust: expected a canonical state path")
	}
	home := s.Root
	for range 4 {
		home = filepath.Dir(home)
	}
	if filepath.Join(resolve.StateRoot(home), "trust") != s.Root {
		return nil, errors.New("trust: invalid state path")
	}
	const flags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
	fd, err := unix.Open("/", flags, 0)
	if err != nil {
		return nil, err
	}
	path := "/"
	for name := range strings.SplitSeq(strings.TrimPrefix(s.Root, "/"), "/") {
		path = filepath.Join(path, name)
		next, err := unix.Openat(fd, name, flags, 0)
		inside := path == home || strings.HasPrefix(path, home+"/")
		if errors.Is(err, unix.ENOENT) && create && inside && path != home {
			if err = unix.Mkdirat(fd, name, 0700); err == nil || errors.Is(err, unix.EEXIST) {
				next, err = unix.Openat(fd, name, flags, 0)
			}
		}
		unix.Close(fd)
		if err != nil {
			return nil, fmt.Errorf("trust: open state directory: %w", err)
		}
		fd = next
		if inside {
			var st unix.Stat_t
			if err := unix.Fstat(fd, &st); err != nil || st.Uid != uint32(os.Geteuid()) || st.Mode&0022 != 0 || (path == s.Root && st.Mode&07777 != 0700) {
				unix.Close(fd)
				return nil, errors.New("trust: state directory must be owned by the operator and the trust directory must have mode 0700")
			}
		}
	}
	return os.NewFile(uintptr(fd), s.Root), nil
}

func validKey(key string) bool { return config.ValidDigest("sha256:" + key) }

func readGrant(dir *os.File, key string) (*Grant, error) {
	if !validKey(key) {
		return nil, errors.New("trust: invalid checkout/profile key")
	}
	file, err := openPrivate(dir, key+".json", unix.O_RDONLY)
	if errors.Is(err, unix.ENOENT) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxRecordBytes+1))
	if err != nil {
		return nil, err
	}
	var g Grant
	if len(data) > maxRecordBytes || json.Unmarshal(data, &g) != nil || (g.Revoked && g.Digest != "") || (!g.Revoked && (!config.ValidDigest(g.Digest) || g.Summary.Prepare.Digest != g.Digest)) {
		return nil, errors.New("trust: invalid grant record")
	}
	return &g, nil
}

func openPrivate(dir *os.File, name string, flags int) (*os.File, error) {
	fd, err := unix.Openat(int(dir.Fd()), name, flags|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0600)
	if err != nil {
		return nil, fmt.Errorf("trust: open record: %w", err)
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil || uint32(st.Mode)&unix.S_IFMT != unix.S_IFREG || st.Mode&07777 != 0600 || st.Uid != uint32(os.Geteuid()) || st.Nlink != 1 {
		unix.Close(fd)
		return nil, errors.New("trust: record or lock must be a singly linked private operator file")
	}
	return os.NewFile(uintptr(fd), name), nil
}

func locked(ctx context.Context, dir *os.File, create bool) (*os.File, error) {
	flags := unix.O_RDWR
	if create {
		flags |= unix.O_CREAT
	}
	lock, err := openPrivate(dir, ".lock", flags)
	if err != nil {
		return nil, err
	}
	for {
		if err := ctx.Err(); err != nil {
			lock.Close()
			return nil, err
		}
		err = unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			return lock, nil
		}
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EINTR) {
			lock.Close()
			return nil, fmt.Errorf("trust: lock updates: %w", err)
		}
		select {
		case <-ctx.Done():
		case <-time.After(20 * time.Millisecond):
		}
	}
}

func (s Store) update(ctx context.Context, key string, g Grant, verify func() error) error {
	if !validKey(key) {
		return errors.New("trust: invalid checkout/profile key")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	data, err := json.Marshal(g)
	if err != nil || len(data) > maxRecordBytes {
		return errors.New("trust: grant summary exceeds store limit")
	}
	dir, err := s.open(true)
	if err != nil {
		return err
	}
	defer dir.Close()
	lock, err := locked(ctx, dir, true)
	if err != nil {
		return err
	}
	defer lock.Close()
	if _, err := readGrant(dir, key); err != nil {
		return err
	}
	if verify != nil {
		if err := verify(); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	var random [16]byte
	rand.Read(random[:])
	name := ".grant-" + hex.EncodeToString(random[:])
	f, err := openPrivate(dir, name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL)
	if err != nil {
		return err
	}
	defer unix.Unlinkat(int(dir.Fd()), name, 0)
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := unix.Renameat(int(dir.Fd()), name, int(dir.Fd()), key+".json"); err != nil {
		return err
	}
	return dir.Sync()
}
