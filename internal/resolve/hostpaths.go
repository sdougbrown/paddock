package resolve

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/sdougbrown/paddock/internal/plan"
)

// TrustRoot returns the reserved location regardless of whether grants exist.
func TrustRoot(home string) string { return filepath.Join(StateRoot(home), "trust") }

// CheckTrustMounts checks plan mounts and engine-owned writable sources.
func CheckTrustMounts(home string, mounts []plan.Mount, writable ...string) error {
	reserved, err := protectedPaths(TrustRoot(home), true)
	if err != nil {
		return fmt.Errorf("trust: resolve reserved storage: %w", err)
	}
	checkBind := func(host string) error {
		if host == "" {
			return nil
		}
		for part := range strings.SplitSeq(host, string(filepath.Separator)) {
			if part == ".." {
				return fmt.Errorf("trust: writable bind %q contains parent traversal", host)
			}
		}
		sources, err := protectedPaths(host, true)
		if err != nil {
			return fmt.Errorf("trust: resolve writable bind %q: %w", host, err)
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
					return fmt.Errorf("trust: compare writable bind %q: %w", host, err)
				}
				if overlap {
					return fmt.Errorf("writable bind %q overlaps reserved trust storage", host)
				}
			}
		}
		return nil
	}
	for _, m := range mounts {
		if !m.ReadOnly {
			if err := checkBind(m.Host); err != nil {
				return err
			}
		}
	}
	for _, host := range writable {
		if err := checkBind(host); err != nil {
			return err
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
