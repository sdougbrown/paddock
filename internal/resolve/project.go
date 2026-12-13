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

func discoverCheckout(ws string, explicit bool) (checkout, error) {
	// Do not search enclosing repositories for an explicit non-root workspace.
	marker := ws
	for ; ; marker = filepath.Dir(marker) {
		if filepath.Base(marker) == ".git" {
			return checkout{}, nil
		}
		if _, err := os.Lstat(filepath.Join(marker, ".git")); err == nil {
			break
		} else if !errors.Is(err, fs.ErrNotExist) {
			return checkout{}, fmt.Errorf("project discovery: %w", err)
		}
		if explicit || marker == filepath.Dir(marker) {
			return checkout{}, nil
		}
	}
	root, err := gitPath(ws, "--show-toplevel")
	if err != nil {
		if _, manifestErr := os.Lstat(filepath.Join(marker, config.ProjectFile)); !errors.Is(manifestErr, fs.ErrNotExist) {
			return checkout{}, errors.New("project discovery: cannot identify Git checkout")
		}
		return checkout{}, nil
	}
	a, err := os.Stat(root)
	if err != nil {
		return checkout{}, err
	}
	b, err := os.Stat(marker)
	if err != nil {
		return checkout{}, err
	}
	if !os.SameFile(a, b) {
		if _, err := os.Lstat(filepath.Join(marker, config.ProjectFile)); !errors.Is(err, fs.ErrNotExist) {
			return checkout{}, errors.New("project discovery: Git checkout differs from selected workspace")
		}
		return checkout{}, nil
	}
	gitDir, err := gitPath(ws, "--absolute-git-dir")
	if err != nil {
		return checkout{}, errors.New("project discovery: cannot identify per-worktree Git directory")
	}
	return checkout{root, gitDir}, nil
}

func discoverProject(scope checkout) (*projectTree, []byte, error) {
	if scope.root == "" {
		return nil, nil, nil
	}
	t, err := openTree(scope.root)
	if err != nil {
		return nil, nil, fmt.Errorf("project discovery: %w", err)
	}
	data, err := t.document(config.ProjectFile)
	if err != nil {
		t.root.Close()
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil, nil
		}
		return nil, nil, fmt.Errorf("%s: %w", config.ProjectFile, err)
	}
	return t, data, nil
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
