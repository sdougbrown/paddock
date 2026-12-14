package main

import (
	"context"

	"fmt"
	"io"
	"os"

	"path/filepath"

	"github.com/sdougbrown/paddock/internal/engine"
	"github.com/sdougbrown/paddock/internal/filelock"
	"github.com/sdougbrown/paddock/internal/plan"
	"github.com/sdougbrown/paddock/internal/runstage"
)

func binPaths(dir, guest string) ([]string, error) {
	b, err := os.ReadFile(filepath.Join(dir, "bin-paths.txt"))
	if err != nil {
		return nil, err
	}
	return runstage.ToolBinPaths(b, guest)
}

// EnsureTools installs every tool cache a plan carries: the operator's
// botfiles agent toolchain and the project's toolchain, each once per target
// and mise config. A warm cache needs neither setup network access nor a mise
// executable, and the two caches invalidate independently.
func EnsureTools(ctx context.Context, eng engine.Engine, p *plan.Plan, stderr io.Writer) error {
	for _, t := range []*plan.ToolsPlan{p.AgentTools, p.Tools} {
		if t == nil {
			continue
		}
		if err := ensureToolSet(ctx, eng, p, t, stderr); err != nil {
			return err
		}
	}
	return nil
}

// ensureToolSet installs one tool cache and mounts it read-only at its guest
// path, recording the resulting bin paths on t.
func ensureToolSet(ctx context.Context, eng engine.Engine, p *plan.Plan, t *plan.ToolsPlan, stderr io.Writer) error {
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
	net, err := runstage.ToolNetwork(p, t)
	if err != nil {
		return err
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
		Workspace: build, Workdir: build, Mounts: []plan.Mount{{Host: tmp, Guest: build}}, Argv: []string{"sh", "-ec", runstage.InstallTools, "sh", build}}
	fmt.Fprintf(stderr, "paddock: installing mise tools for %s into %s\n", t.Target, t.CacheGuest)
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
