package podman

import (
	"strconv"
	"time"

	"github.com/sdougbrown/paddock/internal/runstage"
)

type runSpec = runstage.ContainerArgv

// RunArgv builds a command for a standard podman host reached over SSH.
func RunArgv(s runstage.ContainerArgv) []string { return (&Engine{}).runArgv(s) }

func (e *Engine) execArgv(name string, tty bool, env, args []string) []string {
	return runstage.ExecArgv(e.invocation(), name, tty, env, args)
}

// runArgv builds the argument vector for `podman run`. label=disable keeps
// the bind mounts readable on SELinux-enforcing hosts; sig-proxy=false keeps
// signal delivery single-sourced in forwardSignals.
func (e *Engine) runArgv(s runSpec) []string {
	a := append(e.invocation(), "run", "--rm")
	a = runstage.RunIO(a, s)
	a = append(a, "--init", "--name", s.Name,
		"--cap-add", "NET_ADMIN", "--cap-add", "NET_RAW",
		"--security-opt", "label=disable", "--sig-proxy=false")
	if !e.Sudo {
		a = append(a, "--userns=keep-id", "--user=0:0", "--passwd=false")
		if s.NetworkNone {
			a = append(a, "--network=none")
		}
	}
	if s.CPUs > 0 {
		a = append(a, "--cpus", strconv.Itoa(s.CPUs))
	}
	if s.Memory != "" {
		a = append(a, "-m", s.Memory)
	}
	for _, m := range s.Mounts {
		a = append(a, "-v", runstage.Volume(m.Host, m.Guest, m.ReadOnly))
	}
	a = append(a, "-w", s.Workdir)
	for _, env := range s.Env {
		a = append(a, "-e", env)
	}
	a = append(a, "--entrypoint", s.Entrypoint, s.Image)
	return append(a, s.Args...)
}

// stopArgs is the `podman stop` argv that stops name, killing it after
// grace seconds. Run and the watchdog both stop containers with it.
func stopArgs(name string, grace int) []string {
	return []string{"stop", "-t", strconv.Itoa(grace), name}
}

// stopTimeout bounds a `podman stop` whose grace is grace seconds:
// cliTimeout plus the grace.
func stopTimeout(grace int) time.Duration {
	return cliTimeout + time.Duration(grace)*time.Second
}
