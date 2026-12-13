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

type Project struct {
	Version                      int               `toml:"version"`
	Mise                         string            `toml:"mise"`
	Tools                        map[string]string `toml:"tools"`
	Setup                        SpecSetup         `toml:"setup"`
	Workspace                    SpecContext       `toml:"workspace"`
	Env                          map[string]string `toml:"env"`
	Manifest, MiseTOML, MiseLock []byte            `toml:"-"`
}

// LoadProject captures exactly the bytes to approve and install. A missing
// manifest is optional; a missing referenced mise config is not.
func LoadProject(ws string) (*Project, error) {
	root, err := os.OpenRoot(ws)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	read := func(name string) ([]byte, error) {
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
	data, err := read("paddock.toml")
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	p := &Project{Manifest: data, Mise: "\xff"}
	if err := decode(filepath.Join(ws, "paddock.toml"), data, p); err != nil {
		return nil, err
	}
	if p.Mise != "" {
		if p.MiseTOML, err = read(p.Mise); err != nil {
			return nil, err
		}
		if p.MiseLock, err = read("mise.lock"); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	return p, nil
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
