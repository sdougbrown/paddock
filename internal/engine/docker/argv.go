package docker

import (
	"strconv"
	"time"

	"github.com/sdougbrown/paddock/internal/runstage"
)

type runSpec = runstage.ContainerArgv

// RunArgv builds a command for a standard docker host reached over SSH.
// It never probes the local host's docker CLI for a Podman shim.
func RunArgv(s runstage.ContainerArgv) []string {
	no := false
	return (&Engine{testPodman: &no}).runArgv(s)
}

func (e *Engine) execArgv(name string, tty bool, env, args []string) []string {
	return runstage.ExecArgv([]string{e.bin()}, name, tty, env, args)
}

// runArgv builds the argument vector for `docker run`. sig-proxy=false keeps
// signal delivery single-sourced in forwardSignals. Docker has no rootless
// user-namespace mode to select and no SELinux label flag to pass: Docker's
// own defaults apply, and paddock-init drops privileges inside the container.
//
// A Podman shim gets the flags the podman engine passes: label=disable for the
// bind mounts on an SELinux host, and keep-id with namespace root so
// paddock-init starts privileged and the agent's uid maps onto the invoking
// user.
func (e *Engine) runArgv(s runSpec) []string {
	a := append([]string{e.bin()}, "run", "--rm")
	a = runstage.RunIO(a, s)
	a = append(a, "--init", "--name", s.Name,
		"--cap-add", "NET_ADMIN", "--cap-add", "NET_RAW")
	if shim, rootless := e.podmanShim(); shim {
		a = append(a, "--security-opt", "label=disable")
		if rootless {
			a = append(a, "--userns=keep-id", "--user=0:0", "--passwd=false")
		}
	}
	a = append(a, "--sig-proxy=false")
	if s.NetworkNone {
		a = append(a, "--network=none")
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

// stopArgs is the `docker stop` argv that stops name, killing it after
// grace seconds. Run and the watchdog both stop containers with it.
func stopArgs(name string, grace int) []string {
	return []string{"stop", "-t", strconv.Itoa(grace), name}
}

// stopTimeout bounds a `docker stop` whose grace is grace seconds:
// cliTimeout plus the grace.
func stopTimeout(grace int) time.Duration {
	return cliTimeout + time.Duration(grace)*time.Second
}
