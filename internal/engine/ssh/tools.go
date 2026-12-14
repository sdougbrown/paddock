package ssh

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path"

	"github.com/sdougbrown/paddock/internal/plan"
	"github.com/sdougbrown/paddock/internal/remote"
	"github.com/sdougbrown/paddock/internal/resolve"
	"github.com/sdougbrown/paddock/internal/runstage"
)

func (h *host) installTools(ctx context.Context, p *plan.Plan, slot **plan.ToolsPlan, subdir, runName, id string, sigs <-chan os.Signal) error {
	t := **slot
	*slot = &t
	t.Target = "linux-" + h.arch
	t.Hash = resolve.ToolsHash(t.Target, t.MiseTOML, t.MiseLock)
	root := path.Join(p.Remote.WorkdirRoot, subdir, h.arch, t.Hash)
	var bins bytes.Buffer
	read := remote.Command{Script: `test ! -L "$1/data" && test -d "$1/data" && test ! -L "$1/bin-paths.txt" && test -f "$1/bin-paths.txt" && cat "$1/bin-paths.txt"`, Args: []string{root}, Stdout: &bins}
	code, err := h.tr.Run(ctx, read)
	if err != nil {
		return err
	}
	if code != 0 {
		net, err := runstage.ToolNetwork(p, &t)
		if err != nil {
			return err
		}
		tmp := root + "-" + id
		defer cleanup(h.tr, tmp)
		if err = remote.Checked(ctx, h.tr, remote.Command{Script: `set -eu; umask 077; mkdir -p "$1/build/data" "$1/build/config"; cat > "$1/build/config/mise.toml"`, Args: []string{tmp}, Stdin: bytes.NewReader(t.MiseTOML)}); err != nil {
			return err
		}
		if t.MiseLock != nil {
			if err = remote.Checked(ctx, h.tr, remote.Command{Script: `umask 077; cat > "$1/build/config/mise.lock"`, Args: []string{tmp}, Stdin: bytes.NewReader(t.MiseLock)}); err != nil {
				return err
			}
		}
		const build = "/var/cache/paddock/tools-build"
		install := &plan.Plan{Phase: plan.PhaseSetup, Limits: p.Limits, Network: net, Workspace: build, Workdir: build, Mounts: []plan.Mount{{Host: path.Join(tmp, "build"), Guest: build}}, Argv: []string{"sh", "-ec", runstage.InstallTools, "sh", build}}
		fmt.Fprintf(h.Stderr, "paddock: installing mise tools for %s into %s\n", t.Target, t.CacheGuest)
		code, err = h.run(ctx, install, tmp, runName, id, false, sigs)
		if err != nil {
			return err
		}
		if code != 0 {
			return fmt.Errorf("mise install exited %d", code)
		}
		// Only publish a completed directory. Concurrent installers race on the
		// rename; a loser ignores its failed rename and falls through to read
		// the winner's published root below.
		read.Args = []string{path.Join(tmp, "build")}
		if err = remote.Checked(ctx, h.tr, read); err != nil {
			return fmt.Errorf("mise install: %w", err)
		}
		if _, err = runstage.ToolBinPaths(bins.Bytes(), t.CacheGuest); err != nil {
			return err
		}
		if _, err = h.tr.Run(ctx, remote.Command{Script: `if [ ! -e "$2" ]; then mv -Tn "$1/build" "$2" 2>/dev/null || [ -e "$2" ] || mv "$1/build" "$2" 2>/dev/null || true; fi`, Args: []string{tmp, root}}); err != nil {
			return err
		}
		bins.Reset()
		read.Args = []string{root}
		if err = remote.Checked(ctx, h.tr, read); err != nil {
			return err
		}
	}
	t.BinPaths, err = runstage.ToolBinPaths(bins.Bytes(), t.CacheGuest)
	if err != nil {
		return err
	}
	p.Mounts = append(p.Mounts, plan.Mount{Host: path.Join(root, "data"), Guest: t.CacheGuest, ReadOnly: true})
	return nil
}
