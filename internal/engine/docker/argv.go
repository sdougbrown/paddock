package docker

import (
	"strconv"
	"time"

	"github.com/sdougbrown/paddock/internal/runstage"
)

// runSpec is everything `docker run` needs. It holds no secret values.
type runSpec struct {
	Name        string
	TTY         bool
	NetworkNone bool
	CPUs        int
	Memory      string
	Mounts      []runstage.GuestMount
	Workdir     string   // guest working directory
	Env         []string // NAME=VALUE passed with -e
	Entrypoint  string
	Image       string
	Args        []string // arguments after the image
}

// runArgv builds the argument vector for `docker run`. sig-proxy=false keeps
// signal delivery single-sourced in forwardSignals. Docker has no rootless
// user-namespace mode to select and no SELinux label flag to pass: Docker's
// own defaults apply, and paddock-init drops privileges inside the container.
func (e *Engine) runArgv(s runSpec) []string {
	a := append([]string{e.bin()}, "run", "--rm", "-i")
	if s.TTY {
		a = append(a, "-t")
	}
	a = append(a, "--init", "--name", s.Name,
		"--cap-add", "NET_ADMIN", "--cap-add", "NET_RAW", "--sig-proxy=false")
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
