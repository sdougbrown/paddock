package ssh

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"time"

	"github.com/sdougbrown/paddock/internal/config"
	"github.com/sdougbrown/paddock/internal/engine"
	"github.com/sdougbrown/paddock/internal/engine/docker"
	"github.com/sdougbrown/paddock/internal/engine/podman"
	"github.com/sdougbrown/paddock/internal/initcfg"
	"github.com/sdougbrown/paddock/internal/plan"
	"github.com/sdougbrown/paddock/internal/remote"
	"github.com/sdougbrown/paddock/internal/runstage"
)

const entry = initcfg.StateDir + "/paddock-init"

func (h *host) stage(ctx context.Context, p *plan.Plan, dir, worker string, mounts []runstage.GuestMount, verify bool) error {
	temp, err := os.MkdirTemp("", "paddock-stage-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(temp)
	u := h.user
	d := runstage.RunDirs{State: path.Join(temp, "state"), Settings: path.Join(temp, "settings"), Secrets: path.Join(temp, "secrets"), Log: path.Join(temp, "log")}
	if worker != "" {
		u.Home = path.Join(initcfg.WorkersDir, worker, "home")
		d.State, d.Settings, d.Secrets = temp, temp, temp
		if err = os.Mkdir(path.Join(temp, "home"), 0700); err != nil {
			return err
		}
	} else {
		for _, sub := range []string{d.State, d.Settings, d.Secrets, d.Log} {
			if err = os.Mkdir(sub, 0700); err != nil {
				return err
			}
		}
		// The nested file mount must already exist inside the read-only state bind.
		if err = os.WriteFile(path.Join(d.State, path.Base(entry)), nil, 0600); err != nil {
			return err
		}
	}
	st, err := runstage.Stage(p, u, h.getenv, "", d, mounts, verify)
	if err != nil {
		return err
	}
	data, err := runstage.ResolveSecrets(p.Env, func(k string) (string, bool) { return engine.LookupEnv(h.Getenv, k) })
	if err != nil {
		return err
	}
	if _, err = initcfg.ParseSecrets(data); err != nil {
		return err
	}
	secrets := path.Join(dir, "secrets")
	if worker != "" {
		st.Cfg.Claude.ManagedSettings = nil
		secrets = dir
		if len(data) > 0 {
			st.Cfg.Secrets = path.Join(initcfg.WorkersDir, worker, runstage.SecretsFile)
		}
	}
	if err = initcfg.Write(path.Join(d.State, path.Base(initcfg.ConfigPath)), st.Cfg); err != nil {
		return err
	}
	if err = remote.SendTree(ctx, h.tr, remote.Command{Script: `set -eu; umask 077; mkdir "$1"; tar -xf - -C "$1"`, Args: []string{dir}}, temp, ""); err != nil {
		return fmt.Errorf("stage run: %w", err)
	}
	if len(data) > 0 {
		if err = remote.Checked(ctx, h.tr, remote.Command{Script: `umask 077; set -C; cat > "$1/secrets.env"`, Args: []string{secrets}, Stdin: bytes.NewReader(data)}); err != nil {
			return errors.New("failed to stream remote secrets")
		}
	}
	return nil
}

func (h *host) container(ctx context.Context, p *plan.Plan, base, name string, verify bool) (remote.Command, error) {
	hold := p.Instance != nil
	dir := path.Join(base, "run")
	layout := runstage.MountLayout{Dirs: runstage.RunDirs{State: path.Join(dir, "state"), Log: path.Join(dir, "log"), Secrets: path.Join(dir, "secrets"), Settings: path.Join(dir, "settings")}}
	if hold {
		layout.WorkersDir = path.Join(base, "workers")
		if err := remote.Checked(ctx, h.tr, command("mkdir", "-m", "700", layout.WorkersDir)); err != nil {
			return remote.Command{}, err
		}
	} else if len(p.Claude.ManagedSettings) > 0 {
		layout.UserSettings = runstage.StagedSettings(layout.Dirs)
		layout.UserSettingsAt = runstage.UserSettingsPath(h.user.Home)
	}
	mounts, err := runstage.GuestMounts(p, layout)
	if err != nil {
		return remote.Command{}, err
	}
	s := runstage.ContainerArgv{Name: name, Detach: hold, TTY: runstage.IsTTY(h.Stdin), NetworkNone: p.Network.Policy == initcfg.PolicyNone, CPUs: p.Limits.CPUs, Memory: p.Limits.Memory, Mounts: mounts, Workdir: p.Workdir, Entrypoint: entry, Image: h.image}
	if hold {
		s.Args = []string{initcfg.HoldRole}
		p = &plan.Plan{Workdir: p.Workdir, Network: p.Network, Argv: []string{entry, initcfg.HoldRole}, Claude: plan.ClaudePlan{ManagedSettings: p.Claude.ManagedSettings}}
	}
	if err = h.stage(ctx, p, dir, "", mounts, verify); err != nil {
		return remote.Command{}, err
	}
	// Proxy and verify re-exec via the canonical path. Keep the running
	// executable out of verify's write probes (ETXTBSY masks EROFS).
	for _, guest := range []string{entry, initcfg.InitPath} {
		s.Mounts = append(s.Mounts, runstage.GuestMount{Host: h.bin, Guest: guest, ReadOnly: true})
	}
	argv := docker.RunArgv
	if h.runtime == config.EnginePodman {
		argv = podman.RunArgv
	}
	c := command(argv(s)...)
	c.Stderr = h.Stderr
	return c, nil
}

func (h *host) startHolder(ctx context.Context, p *plan.Plan, base, name string) error {
	c, err := h.container(ctx, p, base, name, false)
	if err != nil {
		return err
	}
	if err = remote.Checked(ctx, h.tr, c); err != nil {
		return fmt.Errorf("start remote holder: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err = remote.Checked(ctx, h.tr, remote.Command{Script: `while ! test -f "$1"; do test "$("$2" inspect -f '{{.State.Running}}' "$3")" = true || exit 1; sleep 0.2; done`, Args: []string{path.Join(base, "workers", initcfg.WorkersReadyName), h.runtime, name}}); err != nil {
		return fmt.Errorf("waiting for remote holder readiness: %w", err)
	}
	return nil
}

func (h *host) run(ctx context.Context, p *plan.Plan, base, name, id string, verify bool, sigs <-chan os.Signal) (code int, err error) {
	var c remote.Command
	tty := runstage.IsTTY(h.Stdin)
	signal := func(sig string, force bool) remote.Command { return command(h.runtime, "kill", "--signal", sig, name) }
	if p.Instance == nil {
		c, err = h.container(ctx, p, base, name, verify)
		if err != nil {
			return 1, err
		}
		defer func() {
			if err != nil || ctx.Err() != nil {
				err = errors.Join(err, removeContainer(h.tr, h.runtime, name))
			}
		}()
	} else {
		dir := path.Join(base, "workers", id)
		defer func() { err = errors.Join(err, cleanup(h.tr, dir)) }()
		if err = h.stage(ctx, p, dir, id, nil, false); err != nil {
			return 1, err
		}
		c = command(runstage.ExecArgv([]string{h.runtime}, name, tty, nil, []string{entry, initcfg.ExecRole, id})...)
		signal = func(sig string, force bool) remote.Command {
			return remote.Command{Script: `test -f "$1/pid" || exit 1; shift; exec "$@"`, Args: []string{dir, h.runtime, "exec", name, entry, initcfg.SignalRole, id, sig}}
		}
	}
	if err = ctx.Err(); err != nil {
		return 1, err
	}
	c.Stdin, c.Stdout, c.Stderr, c.TTY = h.Stdin, h.Stdout, h.Stderr, tty
	return remote.Supervise(ctx, h.tr, c, id, remote.WorkerOptions{Signals: sigs, Debugf: h.debugf, CancelGrace: h.cancelGrace, StopGrace: h.stopGrace}, signal)
}
