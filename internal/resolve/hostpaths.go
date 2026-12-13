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

func (r *Resolver) trustRoot(mounts []plan.Mount) (string, error) {
	home, err := filepath.EvalSymlinks(r.Home)
	if err != nil {
		return "", fmt.Errorf("trust: resolve home: %w", err)
	}
	root := filepath.Join(StateRoot(home), "trust")
	aliases, err := protectedPaths(root, false)
	if err != nil {
		return "", fmt.Errorf("trust: resolve state path: %w", err)
	}
	for _, m := range mounts {
		if m.ReadOnly {
			continue
		}
		for _, alias := range aliases {
			check := hostPathsOverlap
			if alias.dependency {
				check = hostPathContains
			}
			overlap, err := check(m.Host, alias.path)
			if err != nil || overlap {
				return "", errors.New("trust: state overlaps a writable workspace")
			}
		}
	}
	return root, nil
}

// StateRoot returns the default host directory for per-run state.
func StateRoot(home string) string {
	return filepath.Join(home, ".local", "state", "paddock")
}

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
