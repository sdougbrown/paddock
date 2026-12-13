package prepare

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/sdougbrown/paddock/internal/config"
	"github.com/sdougbrown/paddock/internal/engine"
	"github.com/sdougbrown/paddock/internal/initcfg"
	"github.com/sdougbrown/paddock/internal/plan"
	"github.com/sdougbrown/paddock/internal/resolve"
)

type Runtime interface {
	engine.Engine
	PinnedImage(context.Context, string) (engine.Image, error)
}

type Builder struct {
	Store   Store
	Config  config.Root
	Runtime Runtime
}

type Prepared struct {
	Tools, Dependencies Generation
	Versions            []plan.ToolVersion
	// Pending leases remain with the caller through the mount/runtime handoff.
	ToolsLease, DependenciesLease *Lease
	image                         engine.Image
}

func (p Prepared) Close() error {
	var err error
	for _, l := range []*Lease{p.DependenciesLease, p.ToolsLease} {
		if l != nil {
			err = errors.Join(err, l.Close())
		}
	}
	return err
}

// Prepare consumes a previously authorized review; it never opens the checkout.
func (b Builder) Prepare(ctx context.Context, review *resolve.Review, refresh bool) (result Prepared, err error) {
	p, err := review.PreparationInputs()
	if err != nil {
		return result, err
	}
	if p.Engine != config.EnginePodman || p.Target != "linux/amd64" {
		return result, errors.New("unsupported preparation target")
	}
	var artifacts []artifact
	if len(p.Tools) != 0 {
		artifacts, err = lockedArtifacts(p.Tools, p.MisePin)
		if err != nil {
			return result, err
		}
	}
	image, err := b.Runtime.PinnedImage(ctx, p.ImageTag)
	if err != nil {
		return result, err
	}
	if image.OS+"/"+image.Arch != p.Target || !config.ValidDigest(image.ID) || image.ABI == "" {
		return result, errors.New("operator image target or identity does not match preparation")
	}
	result.image = image
	id := Identity{Engine: p.Engine, OS: image.OS, Arch: image.Arch, ABI: image.ABI, Image: image.ID, Installer: p.MisePin}
	encode := func(v any) string { data, _ := json.Marshal(v); return string(data) }
	policy := encode([]any{p.Network.Policy, p.Network.Hosts, p.Limits})
	key := ToolKey(id, policy, encode([]string{p.Manifest, string(p.Mise)}), string(p.Lock), encode(artifacts))
	var pair *pairedRefresh
	if refresh && len(artifacts) != 0 && len(p.Argv) != 0 {
		pair = &pairedRefresh{}
		defer func() {
			if pair.lock != nil {
				pair.lock.Close()
			}
		}()
	}
	defer func() {
		if err != nil {
			// A visible catalog commit may return a pin with an error. Do not
			// launch; release it, or return ownership if even release is uncertain.
			closeErr := result.Close()
			if errors.Is(closeErr, ErrCommitUncertain) {
				closeErr = result.Close()
			}
			err = errors.Join(err, closeErr)
			if closeErr == nil {
				result = Prepared{}
			}
		}
	}()
	if len(artifacts) != 0 {
		result.Tools, result.ToolsLease, err = b.Store.ensure(ctx, key, refresh, p.Engine, pair, func(g Generation, l *Lease) ([]string, error) {
			stage, err := l.Stage()
			if err != nil {
				return nil, err
			}
			source, input := filepath.Join(stage, "source"), filepath.Join(stage, "input")
			if err = stageSources(b.Config, source, artifacts); err != nil {
				return nil, err
			}
			if err = stageInputs(input, []resolve.PreparationFile{{Path: p.Manifest, Data: p.Mise, Mode: 0600}, {Path: "mise.lock", Data: p.Lock, Mode: 0600}}); err != nil {
				return nil, err
			}
			prep := prepPlan(p, g, input, miseArgv(g))
			prep.Mounts = append(prep.Mounts, plan.Mount{Host: source, Guest: plan.PrepSource, ReadOnly: true})
			// This backend consumes only verified local bytes.
			prep.Network = plan.Network{Policy: initcfg.PolicyNone}
			logs := new(bytes.Buffer)
			if err = b.run(ctx, prep, image, l, stage, "mise", &capped{w: logs, left: 64 << 10}); err != nil {
				return nil, err
			}
			if err = discardMiseAliases(g.Host, artifacts); err != nil {
				return nil, err
			}
			if err = validateOutput(g.Host); err != nil {
				return nil, err
			}
			return lockedBins(g, artifacts, logs.String())
		})
		if err != nil {
			return result, err
		}
		for _, a := range artifacts {
			result.Versions = append(result.Versions, plan.ToolVersion{Tool: a.Tool.Name, Requested: a.Tool.Requested, Locked: a.Tool.Locked, TargetResolved: a.Tool.Locked})
		}
	}
	if len(p.Argv) != 0 {
		tools := result.Tools
		dep := DependencyKey(key, p.Scope, p.Snapshot, encode(p.Argv), tools.ID)
		result.Dependencies, result.DependenciesLease, err = b.Store.ensure(ctx, dep, refresh, p.Engine, pair, func(g Generation, l *Lease) ([]string, error) {
			stage, err := l.Stage()
			if err != nil {
				return nil, err
			}
			input := filepath.Join(stage, "input")
			if err = stageInputs(input, p.Files); err != nil {
				return nil, err
			}
			extra := []string{"PADDOCK_OUTPUT=" + g.Guest, "PATH=" + strings.Join(append(append([]string(nil), tools.Bins...), initcfg.DefaultPath), ":")}
			argv := append([]string{"/bin/bash", "-c", `exec -- "$@"`, "paddock-setup"}, p.Argv...)
			prep := prepPlan(p, g, input, cleanArgv(extra, argv))
			if tools.ID != "" {
				prep.Mounts = append(prep.Mounts, plan.Mount{Host: tools.Host, Guest: tools.Guest, ReadOnly: true})
			}
			if err = b.run(ctx, prep, image, l, stage, "setup", nil); err != nil {
				return nil, err
			}
			return nil, validateOutput(g.Host)
		})
		if err != nil {
			return result, err
		}
	}
	return result, nil
}

func prepPlan(p resolve.PreparationInputs, g Generation, input string, argv []string) *plan.Plan {
	return &plan.Plan{Engine: p.Engine, Phase: plan.PhaseSetup, Workdir: plan.PrepInput, Network: p.Network, Limits: p.Limits, Argv: argv,
		Mounts: []plan.Mount{{Host: input, Guest: plan.PrepInput, ReadOnly: true}, {Host: g.Host, Guest: g.Guest}}}
}

func cleanArgv(extra, argv []string) []string {
	home := plan.PrepHome
	env := []string{"/usr/bin/env", "-i", "HOME=" + home, "TMPDIR=/tmp", "XDG_CONFIG_HOME=" + home + "/config", "XDG_CACHE_HOME=" + home + "/cache", "XDG_DATA_HOME=" + home + "/data", "XDG_STATE_HOME=" + home + "/state", "PATH=" + initcfg.DefaultPath}
	return append(append(env, extra...), argv...)
}

func (b Builder) run(ctx context.Context, p *plan.Plan, image engine.Image, l *Lease, stage, step string, stdout io.Writer) error {
	for _, m := range p.Mounts {
		if err := m.Check(); err != nil {
			return err
		}
	}
	f, err := os.OpenFile(filepath.Join(stage, step+".log"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	stderr := &capped{w: f, left: 1 << 20}
	if stdout == nil {
		stdout = stderr
	}
	code, err := b.Runtime.Run(ctx, p, engine.Options{Preparation: &engine.Preparation{Image: image, Lease: l, Stdout: stdout, Stderr: stderr}})
	if err != nil {
		return fmt.Errorf("%s preparation (%s): %w", step, l.Runtime(), err)
	}
	if code != 0 {
		return fmt.Errorf("%s preparation exited %d; see private log for %s", step, code, l.Runtime())
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return nil
}

type capped struct {
	w    io.Writer
	left int
}

func (c *capped) Write(p []byte) (int, error) {
	n := min(c.left, len(p))
	if n != 0 {
		if _, err := c.w.Write(p[:n]); err != nil {
			return 0, err
		}
		c.left -= n
	}
	return len(p), nil
}

func validateOutput(dir string) error {
	return filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return errors.New("prepared output not traversable")
		}
		info, err := d.Info()
		if err != nil {
			return errors.New("prepared output not inspectable")
		}
		st := info.Sys().(*syscall.Stat_t)
		if st.Uid != uint32(os.Geteuid()) || info.Mode()&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky) != 0 {
			return errors.New("prepared output has unsafe ownership or mode")
		}
		mode := os.FileMode(0700)
		if !d.IsDir() {
			if !info.Mode().IsRegular() || st.Nlink != 1 {
				return errors.New("prepared output has an unsafe file type or alias")
			}
			mode = 0600 | info.Mode().Perm()&0100
		}
		if err := os.Chmod(path, mode); err != nil {
			return errors.New("prepared output mode could not be normalized")
		}
		return nil
	})
}
