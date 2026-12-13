package resolve

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"golang.org/x/sys/unix"
)

const (
	maxInputDepth    = 64
	maxInputPath     = 4096
	maxInputEntries  = 8192
	maxInputBytes    = 128 << 20
	maxDocumentBytes = 1 << 20
)

type treeRecord struct {
	path      string
	directory bool
	exec      uint64
	data      []byte
}

type observation struct {
	stat   unix.Stat_t
	names  []string
	listed bool
}

type projectTree struct {
	path    string
	root    *os.File
	seen    map[string]observation
	records []treeRecord
	bytes   int64
	absent  []string
	blocked []string
}

func inputPath(path string) bool {
	if path == "" || path == "." || !filepath.IsLocal(path) || filepath.Clean(path) != path || len(path) > maxInputPath || !utf8.ValidString(path) || strings.ContainsAny(path, "\x00\\*?[]{}") {
		return false
	}
	parts := strings.Split(path, "/")
	if len(parts) > maxInputDepth {
		return false
	}
	for _, name := range parts {
		if strings.EqualFold(name, ".git") {
			return false
		}
	}
	return true
}

func openTree(path string) (*projectTree, error) {
	root, err := openDirectory(path)
	if err != nil {
		return nil, err
	}
	return &projectTree{path: path, root: root, seen: map[string]observation{}}, nil
}

func openDirectory(path string) (*os.File, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return nil, errors.New("expected absolute canonical directory")
	}
	flags := unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
	fd, err := unix.Open("/", flags, 0)
	if err != nil {
		return nil, err
	}
	for part := range strings.SplitSeq(strings.TrimPrefix(path, "/"), "/") {
		if part == "" {
			continue
		}
		next, err := unix.Openat(fd, part, flags, 0)
		unix.Close(fd)
		if err != nil {
			return nil, err
		}
		fd = next
	}
	return os.NewFile(uintptr(fd), path), nil
}

func sameInput(a, b unix.Stat_t) bool {
	return a.Dev == b.Dev && a.Ino == b.Ino && a.Mode == b.Mode && a.Nlink == b.Nlink && a.Uid == b.Uid && a.Gid == b.Gid && a.Size == b.Size && a.Mtim == b.Mtim && a.Ctim == b.Ctim
}

func (t *projectTree) directory(path string) (*os.File, error) {
	parent := t.root
	current := "."
	for name := range strings.SplitSeq(path, "/") {
		if name == "." {
			continue
		}
		current = filepath.Join(current, name)
		f, st, err := openInput(parent, name, unix.S_IFDIR)
		if parent != t.root {
			parent.Close()
		}
		if err != nil {
			return nil, err
		}
		if err := t.observe(current, st); err != nil {
			f.Close()
			return nil, err
		}
		parent = f
	}
	return parent, nil
}

func openInput(parent *os.File, name string, kind uint32) (*os.File, unix.Stat_t, error) {
	var prior, after unix.Stat_t
	if err := unix.Fstatat(int(parent.Fd()), name, &prior, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return nil, after, err
	}
	actual := uint32(prior.Mode) & unix.S_IFMT
	if (actual != unix.S_IFREG && actual != unix.S_IFDIR) || (kind != 0 && actual != kind) || (actual == unix.S_IFREG && prior.Nlink != 1) {
		return nil, after, errors.New("expected a directory or singly linked regular file (no symlinks or special files)")
	}
	flags := unix.O_RDONLY | unix.O_NOFOLLOW | unix.O_NONBLOCK | unix.O_CLOEXEC
	if actual == unix.S_IFDIR {
		flags |= unix.O_DIRECTORY
	}
	fd, err := unix.Openat(int(parent.Fd()), name, flags, 0)
	if err != nil {
		return nil, after, err
	}
	if err := unix.Fstat(fd, &after); err != nil || !sameInput(prior, after) {
		unix.Close(fd)
		return nil, after, errors.New("input changed while opening")
	}
	return os.NewFile(uintptr(fd), name), after, nil
}

func (t *projectTree) observe(path string, st unix.Stat_t) error {
	if prev, ok := t.seen[path]; ok {
		if !sameInput(prev.stat, st) {
			return errors.New("input changed during capture")
		}
	} else {
		if len(t.seen) >= maxInputEntries {
			return errors.New("input tree exceeds 8192 entries")
		}
		t.seen[path] = observation{stat: st}
	}
	return nil
}

func (t *projectTree) document(name string) ([]byte, error) {
	f, st, err := openInput(t.root, name, unix.S_IFREG)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			t.absent = append(t.absent, name)
		}
		return nil, err
	}
	defer f.Close()
	return t.read(name, f, st, maxDocumentBytes)
}

func (t *projectTree) read(path string, f *os.File, st unix.Stat_t, limit int64) ([]byte, error) {
	if st.Size < 0 || st.Size > limit {
		return nil, errors.New("input exceeds byte limit")
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	var after unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &after); err != nil || !sameInput(st, after) || int64(len(data)) != st.Size {
		return nil, errors.New("input changed during read")
	}
	return data, t.observe(path, st)
}

func namesOf(f *os.File) ([]string, error) {
	names, err := f.Readdirnames(maxInputEntries + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	if len(names) > maxInputEntries {
		return nil, errors.New("input tree exceeds 8192 entries")
	}
	slices.Sort(names)
	return names, nil
}

func (t *projectTree) walk(parent *os.File, path string) error {
	if !inputPath(path) {
		return errors.New("noncanonical or over-limit input path")
	}
	for _, blocked := range t.blocked {
		if _, inside := relInside(blocked, strings.ToLower(path)); inside {
			return errors.New("input includes Git metadata")
		}
	}
	f, st, err := openInput(parent, filepath.Base(path), 0)
	if err != nil {
		return err
	}
	defer f.Close()
	if uint32(st.Mode)&unix.S_IFMT == unix.S_IFREG {
		data, err := t.read(path, f, st, maxInputBytes-t.bytes)
		if err != nil {
			return err
		}
		t.bytes += int64(len(data))
		t.records = append(t.records, treeRecord{path: path, exec: uint64(st.Mode & 0111), data: data})
		return nil
	}
	if err := t.observe(path, st); err != nil {
		return err
	}
	names, err := namesOf(f)
	if err != nil {
		return err
	}
	t.seen[path] = observation{stat: st, names: names, listed: true}
	t.records = append(t.records, treeRecord{path: path, directory: true})
	for _, name := range names {
		if err := t.walk(f, filepath.Join(path, name)); err != nil {
			return err
		}
	}
	return nil
}

func (t *projectTree) capture(paths []string) ([]treeRecord, error) {
	names := slices.Clone(paths)
	slices.Sort(names)
	requested := map[string]bool{}
	for _, name := range names {
		if !inputPath(name) {
			return nil, errors.New("input path must be canonical, checkout-relative and within path/depth limits (no globs or Git metadata)")
		}
		if requested[name] {
			return nil, errors.New("duplicate or overlapping input paths")
		}
		for parent := filepath.Dir(name); parent != "."; parent = filepath.Dir(parent) {
			if requested[parent] {
				return nil, errors.New("duplicate or overlapping input paths")
			}
		}
		requested[name] = true
		parent, err := t.directory(filepath.Dir(name))
		if err != nil {
			return nil, fmt.Errorf("open input directory: %w", err)
		}
		err = t.walk(parent, name)
		if parent != t.root {
			parent.Close()
		}
		if err != nil {
			return nil, err
		}
	}
	// Darwin may resolve multiple spellings to the same file or directory.
	type identity struct{ dev, ino uint64 }
	seen := map[identity]bool{}
	for _, rec := range t.records {
		st := t.seen[rec.path].stat
		id := identity{uint64(st.Dev), st.Ino}
		if seen[id] {
			return nil, errors.New("duplicate or overlapping input identities")
		}
		seen[id] = true
	}
	slices.SortFunc(t.records, func(a, b treeRecord) int { return strings.Compare(a.path, b.path) })
	return t.records, nil
}

func (t *projectTree) revalidate() error {
	// Re-open by name, not via the original descriptor alone: a renamed root
	// or parent would otherwise leave a valid descriptor to the wrong tree.
	fresh, err := openDirectory(t.path)
	if err != nil {
		return errors.New("input root changed during capture")
	}
	defer fresh.Close()
	a, err := t.root.Stat()
	if err != nil {
		return err
	}
	b, err := fresh.Stat()
	if err != nil || !os.SameFile(a, b) {
		return errors.New("input root changed during capture")
	}
	for _, name := range t.absent {
		var st unix.Stat_t
		if err := unix.Fstatat(int(fresh.Fd()), name, &st, unix.AT_SYMLINK_NOFOLLOW); !errors.Is(err, unix.ENOENT) {
			return errors.New("input appeared during capture")
		}
	}
	for path, prior := range t.seen {
		parent, err := t.directory(filepath.Dir(path))
		if err != nil {
			return errors.New("input parent changed during capture")
		}
		f, after, err := openInput(parent, filepath.Base(path), 0)
		if parent != t.root {
			parent.Close()
		}
		if err != nil {
			return errors.New("input changed during capture")
		}
		var names []string
		if prior.listed {
			names, err = namesOf(f)
		}
		f.Close()
		if err != nil || !sameInput(prior.stat, after) || !slices.Equal(names, prior.names) {
			return errors.New("input changed during capture")
		}
	}
	return nil
}
