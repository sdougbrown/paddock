// Package trust records approvals of repository-controlled project inputs.
package trust

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/sdougbrown/paddock/internal/config"
	"github.com/sdougbrown/paddock/internal/filelock"
)

// Hash binds approval to the exact snapshot used for resolution.
func Hash(workspace string, p *config.Project) (string, error) {
	if p.Manifest == nil {
		loaded, err := config.LoadProject(workspace)
		if err != nil {
			return "", err
		}
		if loaded == nil {
			return "", os.ErrNotExist
		}
		p = loaded
	}
	h := sha256.New()
	for _, part := range [][]byte{p.Manifest, p.MiseTOML, p.MiseLock} {
		fmt.Fprintf(h, "%d\n", len(part))
		h.Write(part)
	}
	return fmt.Sprintf("sha256:%x", h.Sum(nil)), nil
}

func Summary(p *config.Project) string {
	return fmt.Sprintf("paddock.toml: mise %q, tools %q, setup %q, env %q, readonly %q", p.Mise, p.Tools, p.Setup.Command, slices.Sorted(maps.Keys(p.Env)), p.Workspace.Readonly)
}

type Store struct{ StateRoot string }

func (s Store) load(ws string) (map[string]string, string, error) {
	abs, err := filepath.Abs(ws)
	if err != nil {
		return nil, "", err
	}
	key, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return nil, "", err
	}
	m := map[string]string{}
	data, err := os.ReadFile(filepath.Join(s.StateRoot, "trust.json"))
	if errors.Is(err, os.ErrNotExist) {
		return m, key, nil
	}
	if err != nil {
		return nil, "", err
	}
	if err := json.Unmarshal(data, &m); err != nil || m == nil {
		return nil, "", errors.New("invalid trust.json")
	}
	return m, key, nil
}

func (s Store) Approved(ws, digest string) (bool, error) {
	m, key, err := s.load(ws)
	return digest != "" && m[key] == digest, err
}
func (s Store) Revoke(ws string) error { return s.Approve(ws, "") }
func (s Store) Approve(ws, digest string) error {
	if err := os.MkdirAll(s.StateRoot, 0700); err != nil {
		return err
	}
	lock, err := filelock.Acquire(filepath.Join(s.StateRoot, "trust.lock"))
	if err != nil {
		return err
	}
	defer lock.Close()
	m, key, err := s.load(ws)
	if err != nil {
		return err
	}
	if digest == "" {
		delete(m, key)
	} else {
		m[key] = digest
	}
	f, err := os.CreateTemp(s.StateRoot, "trust-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(m)
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), filepath.Join(s.StateRoot, "trust.json"))
}
