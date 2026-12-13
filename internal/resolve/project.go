package resolve

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/sdougbrown/paddock/internal/config"
	"github.com/sdougbrown/paddock/internal/plan"
)

type checkout struct{ root, gitDir string }

func gitPath(dir, flag string) (string, error) {
	cmd := exec.Command("git", "-C", dir, "rev-parse", flag)
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, "GIT_") {
			cmd.Env = append(cmd.Env, entry)
		}
	}
	// Rev-parse emits literal paths followed by one newline.
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	path := strings.TrimSuffix(string(out), "\n")
	if !filepath.IsAbs(path) {
		return "", errors.New("Git did not report an absolute path")
	}
	return filepath.EvalSymlinks(path)
}

func discoverProject(ws string, explicit bool) (checkout, *projectTree, []byte, error) {
	// Do not search enclosing repositories for an explicit non-root workspace.
	for dir := ws; ; dir = filepath.Dir(dir) {
		if _, err := os.Lstat(filepath.Join(dir, ".git")); err == nil {
			break
		} else if !errors.Is(err, fs.ErrNotExist) {
			return checkout{}, nil, nil, fmt.Errorf("project discovery: %w", err)
		}
		if explicit || dir == filepath.Dir(dir) {
			return checkout{}, nil, nil, nil
		}
	}
	root, err := gitPath(ws, "--show-toplevel")
	if err != nil {
		// A repo's Git directory (including a linked-worktree gitdir) is not
		// a checkout. An unusable Git context with a manifest must not fall back.
		for dir := ws; ; dir = filepath.Dir(dir) {
			if filepath.Base(dir) == ".git" {
				return checkout{}, nil, nil, nil
			}
			_, manifestErr := os.Lstat(filepath.Join(dir, config.ProjectFile))
			if !errors.Is(manifestErr, fs.ErrNotExist) {
				return checkout{}, nil, nil, errors.New("project discovery: cannot identify Git checkout")
			}
			if explicit || dir == filepath.Dir(dir) {
				return checkout{}, nil, nil, nil
			}
		}
	}
	if explicit && root != ws {
		a, err := os.Stat(root)
		if err != nil {
			return checkout{}, nil, nil, err
		}
		b, err := os.Stat(ws)
		if err != nil {
			return checkout{}, nil, nil, err
		}
		if !os.SameFile(a, b) {
			return checkout{}, nil, nil, nil
		}
	}
	t, err := openTree(root)
	if err != nil {
		return checkout{}, nil, nil, fmt.Errorf("project discovery: %w", err)
	}
	data, err := t.document(config.ProjectFile)
	if err != nil {
		t.root.Close()
		if errors.Is(err, fs.ErrNotExist) {
			return checkout{}, nil, nil, nil
		}
		return checkout{}, nil, nil, fmt.Errorf("%s: %w", config.ProjectFile, err)
	}
	gitDir, err := gitPath(ws, "--absolute-git-dir")
	if err != nil {
		t.root.Close()
		return checkout{}, nil, nil, errors.New("project discovery: cannot identify per-worktree Git directory")
	}
	return checkout{root, gitDir}, t, data, nil
}

func protectProject(p *plan.Plan, project *config.Project, root, profilePath string) error {
	for _, sub := range project.Protect {
		if !inputPath(sub) {
			return errors.New("paddock.toml: protect: expected a canonical checkout-relative directory")
		}
		path, err := readonlySubpath(root, sub)
		if err != nil {
			return fmt.Errorf("paddock.toml: protect %q: %w", sub, err)
		}
		rel, inside := relInside(p.Workspace, path)
		if !inside || rel == "." || path == root {
			return fmt.Errorf("paddock.toml: protect %q conflicts with %q workspace: must be strictly inside the mounted primary workspace", sub, profilePath)
		}
		if hasMount(p.Mounts, path) {
			continue
		}
		m := plan.Mount{Host: path, Guest: path, ReadOnly: true}
		if err := m.Check(); err != nil {
			return fmt.Errorf("paddock.toml: protect: %w", err)
		}
		p.Mounts = append(p.Mounts, m)
	}
	return nil
}
