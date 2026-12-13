package podman

import (
	"strconv"
	"time"

	"github.com/sdougbrown/paddock/internal/runstage"
)

// runSpec is everything `podman run` needs. It holds no secret values.
type runSpec struct {
	Name        string
	TTY         bool
	CPUs        int
	Memory      string
	Mounts      []runstage.GuestMount
	Workdir     string   // guest working directory
	Env         []string // NAME=VALUE passed with -e
	Entrypoint  string
	Image       string
	Args        []string // arguments after the image
	Preparation bool
	PinnedImage bool
	NetworkNone bool
	HooksDir    string
}

// runArgv builds the argument vector for `podman run`. label=disable keeps
// the bind mounts readable on SELinux-enforcing hosts; sig-proxy=false keeps
// signal delivery single-sourced in forwardSignals.
func (e *Engine) runArgv(s runSpec) []string {
	a := e.invocation()
	if !e.Sudo {
		a = append(a, "--default-mounts-file=/dev/null")
	}
	if s.Preparation || s.PinnedImage {
		a = append(a, "--hooks-dir="+s.HooksDir)
	}
	a = append(a, "run", "--rm")
	if !s.Preparation {
		a = append(a, "-i")
	}
	if s.TTY {
		a = append(a, "-t")
	}
	a = append(a, "--init", "--name", s.Name,
		"--cap-add", "NET_ADMIN", "--cap-add", "NET_RAW",
		"--security-opt", "label=disable", "--sig-proxy=false")
	if !e.Sudo {
		a = append(a, "--userns=keep-id", "--user=0:0", "--passwd=false")
		if s.NetworkNone {
			a = append(a, "--network=none")
		}
	}
	if s.Preparation || s.PinnedImage {
		a = append(a, "--pull=never", "--image-volume=ignore")
	}
	if s.Preparation {
		a = append(a, "--http-proxy=false", "--log-driver=none",
			"--env-host=false", "--hosts-file=none", "--no-healthcheck", "--systemd=false", "--sdnotify=ignore",
			"--pid=private", "--ipc=private", "--uts=private", "--cgroupns=private", "--privileged=false")
		if !s.NetworkNone {
			a = append(a, "--network=bridge")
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
