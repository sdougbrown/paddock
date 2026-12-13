package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/sdougbrown/paddock/internal/engine"
	"github.com/sdougbrown/paddock/internal/filelock"
	"github.com/sdougbrown/paddock/internal/initcfg"
	"github.com/sdougbrown/paddock/internal/plan"
)

const installTools = `
export MISE_DATA_DIR="$1/data" MISE_CONFIG_DIR="$1/mise-cfg" MISE_TRUSTED_CONFIG_PATHS="$1/config"
export MISE_CACHE_DIR=/tmp/mise-cache MISE_STATE_DIR=/tmp/mise-state
build=$1
set --
if [ -f "$build/config/mise.lock" ]; then set -- --locked; fi
mise -C "$build/config" install "$@" >&2
bins=$(mise -C "$build/config" bin-paths)
printf '%s\n' "$bins" | while IFS= read -r bin; do
  case "$bin" in "$MISE_DATA_DIR"/*) printf '%s\n' "${bin#"$MISE_DATA_DIR"/}";; esac
done > "$build/bin-paths.txt"
`

func binPaths(dir, guest string) ([]string, error) {
	b, err := os.ReadFile(filepath.Join(dir, "bin-paths.txt"))
	if err != nil {
		return nil, err
	}
	var bins []string
	for rel := range strings.SplitSeq(strings.TrimSuffix(string(b), "\n"), "\n") {
		if !filepath.IsLocal(rel) || strings.ContainsAny(rel, ":\x00") {
			return nil, errors.New("mise: empty or invalid relative bin path")
		}
		bins = append(bins, path.Join(guest, rel))
	}
	return bins, nil
}

// EnsureTools installs once per target and mise config. A warm cache needs
// neither setup network access nor a mise executable.
func EnsureTools(ctx context.Context, eng engine.Engine, p *plan.Plan, stderr io.Writer) error {
	t := p.Tools
	root := t.CacheHost
	marker := filepath.Join(root, ".complete")
	attach := func(bins []string) {
		t.BinPaths = bins
		p.Mounts = append(p.Mounts, plan.Mount{Host: filepath.Join(root, "data"), Guest: t.CacheGuest, ReadOnly: true})
	}
	hit := func() bool {
		if _, err := os.Stat(marker); err != nil {
			return false
		}
		bins, err := binPaths(root, t.CacheGuest)
		if err != nil {
			return false
		}
		attach(bins)
		return true
	}
	if hit() {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(root), 0700); err != nil {
		return err
	}
	lock, err := filelock.Acquire(root + ".lock")
	if err != nil {
		return err
	}
	defer lock.Close()
	if hit() {
		return nil
	}
	net := p.Network
	if p.Phase != plan.PhaseSetup && net.Policy != initcfg.PolicyHost {
		if t.NetworkError != nil {
			return fmt.Errorf("mise install: %w", t.NetworkError)
		}
		net = t.Network
	}
	if net.Policy == initcfg.PolicyNone || net.Policy == "" {
		return errors.New("mise install requires setup network access (policy is none)")
	}
	tmp := root + ".tmp"
	if err := os.RemoveAll(tmp); err != nil {
		return err
	}
	for _, d := range []string{"config", "data"} {
		if err := os.MkdirAll(filepath.Join(tmp, d), 0700); err != nil {
			return err
		}
	}
	if err := os.WriteFile(filepath.Join(tmp, "config", "mise.toml"), t.MiseTOML, 0600); err != nil {
		return err
	}
	if t.MiseLock != nil {
		if err := os.WriteFile(filepath.Join(tmp, "config", "mise.lock"), t.MiseLock, 0600); err != nil {
			return err
		}
	}
	build := "/var/cache/paddock/tools-build"
	if p.Engine == "bwrap" {
		build = tmp
	}
	install := &plan.Plan{Profile: p.Profile, Engine: p.Engine, Image: p.Image, Limits: p.Limits, Network: net, Phase: plan.PhaseSetup,
		Workspace: build, Workdir: build, Mounts: []plan.Mount{{Host: tmp, Guest: build}}, Argv: []string{"sh", "-ec", installTools, "sh", build}}
	fmt.Fprintf(stderr, "paddock: installing mise tools for %s\n", t.Target)
	code, err := eng.Run(ctx, install, engine.Options{})
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("mise install exited %d", code)
	}
	bins, err := binPaths(tmp, t.CacheGuest)
	if err != nil {
		return err
	}
	if err := os.RemoveAll(root); err != nil {
		return err
	}
	if err := os.Rename(tmp, root); err != nil {
		return err
	}
	f, err := os.OpenFile(marker, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	attach(bins)
	return nil
}
