package config

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"unicode"
)

// Project is the workspace manifest paddock reads: paddock.toml when the
// workspace has one, else a .devcontainer/devcontainer.json subset.
type Project struct {
	Version   int               `toml:"version"`
	Mise      string            `toml:"mise"`
	Tools     map[string]string `toml:"tools"`
	Setup     SpecSetup         `toml:"setup"`
	Workspace SpecContext       `toml:"workspace"`
	Env       map[string]string `toml:"env"`
	// Manifest is the exact bytes to approve; MiseTOML and MiseLock are the
	// referenced mise config, empty for a devcontainer project.
	Manifest, MiseTOML, MiseLock []byte `toml:"-"`
	// ManifestPath is the manifest's path relative to the workspace.
	ManifestPath string `toml:"-"`
	// BaseImage is the image the embedded paddock/base layer builds on, from
	// a devcontainer image property. Empty means the embedded default.
	BaseImage string `toml:"-"`
	// Build is a devcontainer build block, which paddock builds to a base
	// image tag before the embedded layer.
	Build *ProjectBuild `toml:"-"`
}

// LoadProject captures exactly the bytes to approve and install. A missing
// manifest is optional; a missing referenced mise config is not.
//
// paddock.toml wins when it exists. Otherwise the devcontainer manifest, if
// any, supplies a project: the same approval flow covers both.
func LoadProject(ws string) (*Project, error) {
	root, err := os.OpenRoot(ws)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	data, err := readRootFile(root, "paddock.toml")
	switch {
	case err == nil:
	case errors.Is(err, os.ErrNotExist):
		return loadDevcontainerProject(root, ws)
	default:
		return nil, err
	}
	p := &Project{Manifest: data, ManifestPath: "paddock.toml", Mise: "\xff"}
	if err := decode(filepath.Join(ws, "paddock.toml"), data, p); err != nil {
		return nil, err
	}
	if p.Mise != "" {
		if p.MiseTOML, err = readRootFile(root, p.Mise); err != nil {
			return nil, err
		}
		if p.MiseLock, err = readRootFile(root, "mise.lock"); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	return p, nil
}

// loadDevcontainerProject reads the devcontainer manifest the workspace
// commits, if any: .devcontainer/devcontainer.json first, then
// .devcontainer.json.
func loadDevcontainerProject(root *os.Root, ws string) (*Project, error) {
	for _, name := range []string{DevcontainerFile, DevcontainerRootFile} {
		data, err := readRootFile(root, name)
		switch {
		case err == nil:
			return loadDevcontainer(root, ws, name, data)
		case errors.Is(err, os.ErrNotExist):
			continue
		default:
			return nil, err
		}
	}
	return nil, nil
}

// readRootFile reads name through root without following a symlink out of it,
// and requires a regular file.
func readRootFile(root *os.Root, name string) ([]byte, error) {
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("%s: expected regular file", name)
	}
	return io.ReadAll(f)
}

func (p *Project) validate() error {
	if p.Version != 1 {
		return fmt.Errorf("version must be 1")
	}
	switch p.Mise {
	case "\xff":
		p.Mise = "" // absent, unlike an explicitly empty string
	case "mise.toml", ".mise.toml":
		if len(p.Tools) > 0 {
			return fmt.Errorf("mise cannot be combined with tools")
		}
	default:
		return fmt.Errorf("mise must be mise.toml or .mise.toml")
	}
	for name, v := range p.Tools {
		if name == "" || strings.IndexFunc(name, unicode.IsSpace) >= 0 || strings.IndexFunc(name, unicode.IsControl) >= 0 || v == "" || strings.ContainsAny(v, "\r\n\x00") {
			return fmt.Errorf("tools.%q: invalid tool name or version", name)
		}
	}
	return p.validateCommon()
}

// validateCommon applies the rules both manifest kinds satisfy. Setup pairing
// is not one of them: a project may set cache_key and inherit the command from
// a spec, so the pairing is checked on the merged setup at resolve time.
func (p *Project) validateCommon() error {
	if err := CheckCacheDir(p.Setup.CacheDir); err != nil {
		return err
	}
	return (&Spec{Setup: p.Setup, Env: p.Env}).validate()
}

func CheckCacheDir(d string) error {
	const prefix = "/var/cache/paddock/"
	if d != "" && (path.Clean(d) != d || !strings.HasPrefix(d, prefix)) {
		return fmt.Errorf("setup.cache_dir: %q must be a clean absolute path strictly under %s", d, prefix)
	}
	return nil
}

// Source names the manifest for messages: the path relative to the workspace.
func (p *Project) Source() string {
	if p.ManifestPath == "" {
		return "paddock.toml"
	}
	return p.ManifestPath
}
