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
	"strconv"
	"strings"

	"github.com/sdougbrown/paddock/internal/config"
	"github.com/sdougbrown/paddock/internal/filelock"
)

// Hash binds approval to the exact snapshot used for resolution: the manifest
// bytes, the mise config and lock it references, and a workspace Dockerfile
// and build context that produce the project's base image.
func Hash(p *config.Project) (string, error) {
	if p == nil || p.Manifest == nil {
		return "", errors.New("project manifest bytes are required for hashing")
	}
	h := sha256.New()
	for _, part := range [][]byte{p.Manifest, p.MiseTOML, p.MiseLock} {
		fmt.Fprintf(h, "%d\n", len(part))
		h.Write(part)
	}
	if b := p.Build; b != nil {
		fmt.Fprintf(h, "build\n")
		h.Write([]byte(b.Digest))
	}
	return fmt.Sprintf("sha256:%x", h.Sum(nil)), nil
}

// Summary is the approval prompt's one-line description of what a project
// manifest asks for. It names the manifest, then each non-empty section, so an
// operator reads the settings rather than a Go map.
func Summary(p *config.Project) string {
	parts := []string{}
	if p.Mise != "" {
		parts = append(parts, "mise="+p.Mise)
	}
	if len(p.Tools) > 0 {
		tools := make([]string, 0, len(p.Tools))
		for _, name := range slices.Sorted(maps.Keys(p.Tools)) {
			tools = append(tools, name+"="+p.Tools[name])
		}
		parts = append(parts, "tools=["+strings.Join(tools, ", ")+"]")
	}
	if b := p.Build; b != nil {
		parts = append(parts, "image=["+b.Ref+" (context "+b.ContextRef+")]")
	} else if p.BaseImage != "" {
		parts = append(parts, "image="+p.BaseImage)
	}
	if len(p.Setup.Command) > 0 {
		parts = append(parts, "setup="+command(p.Setup.Command))
	}
	if p.Setup.CacheDir != "" || p.Setup.CacheKey != "" {
		cache := []string{}
		if p.Setup.CacheDir != "" {
			cache = append(cache, "dir="+p.Setup.CacheDir)
		}
		if p.Setup.CacheKey != "" {
			cache = append(cache, "key="+p.Setup.CacheKey)
		}
		parts = append(parts, "cache=["+strings.Join(cache, ", ")+"]")
	}
	if len(p.Env) > 0 {
		parts = append(parts, "env=["+strings.Join(slices.Sorted(maps.Keys(p.Env)), ", ")+"]")
	}
	if len(p.Workspace.Readonly) > 0 {
		parts = append(parts, "readonly="+command(p.Workspace.Readonly))
	}
	if len(parts) == 0 {
		return p.Source() + ": no settings"
	}
	return p.Source() + ": " + strings.Join(parts, ", ")
}

// command renders an argv or path list, quoting the entries that need it.
func command(argv []string) string {
	quoted := make([]string, len(argv))
	for i, arg := range argv {
		if arg == "" || strings.ContainsAny(arg, " \t\n\"'") {
			quoted[i] = strconv.Quote(arg)
			continue
		}
		quoted[i] = arg
	}
	return "[" + strings.Join(quoted, " ") + "]"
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
