package resolve

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/sdougbrown/paddock/internal/plan"
)

// TrustRoot returns the reserved location regardless of whether grants exist.
func TrustRoot(home string) string { return filepath.Join(StateRoot(home), "trust") }

// The leading dot keeps this directory outside the setup cache's spec namespace.
func PreparedRoot(home string) string { return filepath.Join(CacheRoot(home), ".prepared") }

// PreparedMaskTargets computes where an ordinary read-only ancestor bind
// would expose the store. Other aliases must be refused, not masked.
func PreparedMaskTargets(home string, mounts []plan.Mount, writable ...string) ([]string, error) {
	root := PreparedRoot(home)
	if err := checkStorageMounts(root, "prepared", "writable bind", writable); err != nil {
		return nil, err
	}
	paths, err := protectedPaths(root, true)
	if err != nil {
		return nil, err
	}
	canonical := paths[len(paths)-1].path
	mask := make([]string, len(mounts))
	for i, m := range mounts {
		if !m.ReadOnly {
			if err := checkStorageMounts(root, "prepared", "writable bind", []string{m.Host}); err != nil {
				return nil, err
			}
			continue
		}
		sources, err := protectedPaths(m.Host, true)
		if errors.Is(err, syscall.ENOTDIR) {
			continue
		}
		if err != nil {
			return nil, err
		}
		source := sources[len(sources)-1].path
		rel, inside := relInside(source, canonical)
		if !inside || rel == "." {
			if err := checkStorageMounts(root, "prepared", "bind", []string{m.Host}); err != nil {
				return nil, err
			}
			continue
		}
		if !path.IsAbs(m.Guest) || path.Clean(m.Guest) != m.Guest {
			return nil, errors.New("ambiguous prepared storage guest mask")
		}
		target := path.Join(m.Guest, filepath.ToSlash(rel))
		if err := (plan.Mount{Guest: target}).Check(); err != nil {
			return nil, errors.New("prepared storage mask overlaps an engine path")
		}
		mask[i] = target
	}
	var targets []string
	for i, target := range mask {
		if target == "" {
			continue
		}
		for j, other := range mounts {
			if mask[j] == target {
				continue
			}
			g := path.Clean(other.Guest)
			if g == target || strings.HasPrefix(g, target+"/") || (j > i && (g == "/" || strings.HasPrefix(target, g+"/"))) {
				return nil, errors.New("ambiguous mount overlaps a prepared storage mask")
			}
		}
		targets = append(targets, target)
	}
	slices.Sort(targets)
	return slices.Compact(targets), nil
}

// ReservePreparedRoot creates only the private mountpoint, without metadata.
func ReservePreparedRoot(home string) (string, error) {
	if !filepath.IsAbs(home) {
		return "", errors.New("prepared storage requires an absolute home")
	}
	root := PreparedRoot(home)
	if err := os.MkdirAll(filepath.Dir(root), 0700); err != nil {
		return "", err
	}
	if err := os.Mkdir(root, 0700); err != nil && !errors.Is(err, fs.ErrExist) {
		return "", err
	}
	info, err := os.Lstat(root)
	if err != nil || info.Mode() != fs.ModeDir|0700 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
		return "", errors.New("prepared storage requires a private operator directory")
	}
	return filepath.EvalSymlinks(root)
}

// CheckTrustMounts checks plan mounts and engine-owned writable sources.
func CheckTrustMounts(home string, mounts []plan.Mount, writable ...string) error {
	sources := append([]string(nil), writable...)
	for _, m := range mounts {
		if !m.ReadOnly {
			sources = append(sources, m.Host)
		}
	}
	return checkStorageMounts(TrustRoot(home), "trust", "writable bind", sources)
}

// CheckWorkerTrustMounts refuses alternate exposure of the trust store.
func CheckWorkerTrustMounts(home string, mounts []plan.Mount) error {
	var hosts []string
	for _, m := range mounts {
		hosts = append(hosts, m.Host)
	}
	return checkStorageMounts(TrustRoot(home), "trust", "bind", hosts)
}

func checkStorageMounts(root, storageName, bindName string, hosts []string) error {
	reserved, err := protectedPaths(root, true)
	if err != nil {
		return fmt.Errorf("%s: resolve reserved storage: %w", storageName, err)
	}
	for _, host := range hosts {
		if host == "" {
			continue
		}
		for part := range strings.SplitSeq(host, string(filepath.Separator)) {
			if part == ".." {
				return fmt.Errorf("%s: %s %q contains parent traversal", storageName, bindName, host)
			}
		}
		sources, err := protectedPaths(host, true)
		if storageName == "prepared" && errors.Is(err, syscall.ENOTDIR) {
			// An unreachable source cannot expose the store. Leave its ordinary
			// mount error to the engine.
			continue
		}
		if err != nil {
			return fmt.Errorf("%s: resolve %s %q: %w", storageName, bindName, host, err)
		}
		for _, source := range sources {
			if source.dependency {
				continue
			}
			for _, storage := range reserved {
				check := hostPathsOverlap
				if storage.dependency {
					check = hostPathContains
				}
				overlap, err := check(source.path, storage.path)
				if err == nil && !overlap && !storage.dependency {
					overlap, err = prospectiveOverlap(source.path, storage.path)
				}
				if err != nil {
					return fmt.Errorf("%s: compare %s %q: %w", storageName, bindName, host, err)
				}
				if overlap {
					return fmt.Errorf("%s %q overlaps reserved %s storage", bindName, host, storageName)
				}
			}
		}
	}
	return nil
}

// Missing names have no inode to compare. Reserve case-equivalent suffixes
// under the same existing directory rather than guessing its case rules.
func prospectiveOverlap(a, b string) (bool, error) {
	anchor := func(path string) (os.FileInfo, []string, error) {
		var suffix []string
		for {
			info, err := os.Lstat(path)
			if !errors.Is(err, fs.ErrNotExist) {
				return info, suffix, err
			}
			suffix = append(suffix, filepath.Base(path))
			path = filepath.Dir(path)
		}
	}
	aDir, aSuffix, err := anchor(a)
	if err != nil {
		return false, err
	}
	bDir, bSuffix, err := anchor(b)
	if err != nil {
		return false, err
	}
	if len(aSuffix) == 0 || len(bSuffix) == 0 || !os.SameFile(aDir, bDir) {
		return false, nil
	}
	for i := range min(len(aSuffix), len(bSuffix)) {
		if !strings.EqualFold(aSuffix[len(aSuffix)-1-i], bSuffix[len(bSuffix)-1-i]) {
			return false, nil
		}
	}
	return true, nil
}

// StateRoot returns the default host directory for per-run state.
func StateRoot(home string) string {
	return filepath.Join(home, ".local", "state", "paddock")
}

// RunsRoot holds disposable run state, separate from trust records.
func RunsRoot(stateRoot string) string { return filepath.Join(stateRoot, "runs") }

// TranscriptRoot returns the host directory containing Claude transcripts.
func TranscriptRoot(home string) string {
	return filepath.Join(home, ".claude", "projects")
}

type protectedPath struct {
	path       string
	dependency bool
}

// protectedPaths includes both endpoints and every location that can affect
// resolution. Paddock may not have created the final directories yet.
func protectedPaths(path string, allowDangling bool) ([]protectedPath, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	root := string(filepath.Separator)
	paths := []protectedPath{{path: abs}}
	resolved := root
	parts := strings.Split(abs, root)
	links := 0
	for len(parts) > 0 {
		part := parts[0]
		parts = parts[1:]
		switch part {
		case "", ".":
			continue
		case "..":
			paths = append(paths, protectedPath{path: resolved, dependency: true})
			resolved = filepath.Dir(resolved)
			continue
		}
		next := filepath.Join(resolved, part)
		info, err := os.Lstat(next)
		if errors.Is(err, fs.ErrNotExist) {
			resolved = next
			continue
		}
		if err != nil {
			return nil, err
		}
		if info.Mode()&os.ModeSymlink == 0 {
			resolved = next
			continue
		}
		if _, err := os.Stat(next); err != nil && !(allowDangling && errors.Is(err, fs.ErrNotExist)) {
			return nil, err
		}
		links++
		if links > 255 {
			return nil, fmt.Errorf("too many symlinks resolving %q", abs)
		}
		target, err := os.Readlink(next)
		if err != nil {
			return nil, err
		}
		paths = append(paths, protectedPath{path: next, dependency: true})
		if filepath.IsAbs(target) {
			resolved = root
		}
		parts = append(strings.Split(target, root), parts...)
	}
	return append(paths, protectedPath{path: resolved}), nil
}

func hostPathsOverlap(a, b string) (bool, error) {
	contains, err := hostPathContains(a, b)
	if err != nil || contains {
		return contains, err
	}
	return hostPathContains(b, a)
}

// hostPathContains compares existing ancestors by identity, so alternate
// spellings on case-insensitive volumes cannot bypass a lexical guard.
func hostPathContains(root, path string) (bool, error) {
	if _, inside := relInside(root, path); inside {
		return true, nil
	}
	rootInfo, err := os.Lstat(root)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	for dir := path; ; dir = filepath.Dir(dir) {
		info, err := os.Lstat(dir)
		if err == nil && os.SameFile(rootInfo, info) {
			return true, nil
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return false, err
		}
		if dir == filepath.Dir(dir) {
			return false, nil
		}
	}
}
