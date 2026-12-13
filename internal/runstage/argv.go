package runstage

import (
	"fmt"
	"path"
	"strings"

	"github.com/sdougbrown/paddock/internal/initcfg"
	"github.com/sdougbrown/paddock/internal/plan"
)

func RunIO(a []string, s ContainerArgv) []string {
	if s.Detach {
		return append(a, "-d")
	}
	a = append(a, "-i")
	if s.TTY {
		a = append(a, "-t")
	}
	return a
}

func ExecArgv(a []string, name string, tty bool, env, args []string) []string {
	a = RunIO(append(a, "exec"), ContainerArgv{TTY: tty})
	for _, v := range env {
		a = append(a, "-e", v)
	}
	return append(append(a, name), args...)
}

// GuestMount is one bind mount into the guest. The run's -v flags and the
// init config's verify list are both derived from the same []GuestMount.
type GuestMount struct {
	Host, Guest string
	ReadOnly    bool
}

// MountLayout holds the paddock-managed host paths that join the plan's mounts.
type MountLayout struct {
	WorkersDir     string
	Dirs           RunDirs
	BinDir         string // host dir mounted at initcfg.BinDir; empty for none
	TranscriptDir  string // same path on host and in the guest
	UserSettings   string // host file mounted read-only at UserSettingsAt; empty for none
	UserSettingsAt string
}

// GuestMounts lists the plan's mounts followed by the paddock-managed ones.
// Each plan mount must pass plan.Mount.Check, the rule resolve applies, and
// must not target the engine's own transcript or user-settings paths. A
// managed mount whose host path contains ':' is an error, since
// `-v host:guest[:ro]` cannot express it.
func GuestMounts(p *plan.Plan, l MountLayout) ([]GuestMount, error) {
	engineOwned := []string{l.TranscriptDir}
	if l.UserSettings != "" {
		engineOwned = append(engineOwned, l.UserSettingsAt)
	}
	if err := CheckMountTargets(p, engineOwned); err != nil {
		return nil, err
	}
	var ms []GuestMount
	for _, m := range p.Mounts {
		ms = append(ms, GuestMount{m.Host, m.Guest, m.ReadOnly})
	}
	managed := []GuestMount{
		{l.Dirs.State, initcfg.StateDir, true},
		{l.Dirs.Secrets, initcfg.SecretsDir, false},
		{l.Dirs.Log, initcfg.LogDir, false},
	}
	if l.WorkersDir != "" {
		managed = append(managed, GuestMount{l.WorkersDir, initcfg.WorkersDir, false})
	}
	if l.BinDir != "" {
		managed = append(managed, GuestMount{l.BinDir, initcfg.BinDir, true})
	}
	if l.TranscriptDir != "" {
		managed = append(managed, GuestMount{l.TranscriptDir, l.TranscriptDir, false})
	}
	if l.UserSettings != "" {
		managed = append(managed, GuestMount{l.UserSettings, l.UserSettingsAt, true})
	}
	for _, m := range managed {
		for _, s := range []string{m.Host, m.Guest} {
			if strings.Contains(s, ":") {
				return nil, fmt.Errorf("mount path %q contains ':'", s)
			}
		}
	}
	return append(ms, managed...), nil
}

// AtOrUnder reports whether guest path p is one of dirs or lies under one
// of them.
func AtOrUnder(p string, dirs ...string) bool {
	p, dirs = path.Clean(p), cleanDirs(dirs)
	for _, dir := range dirs {
		if dir == "" {
			continue
		}
		if p == dir || strings.HasPrefix(p, dir+"/") {
			return true
		}
	}
	return false
}

func cleanDirs(dirs []string) []string {
	out := make([]string, 0, len(dirs))
	for _, d := range dirs {
		out = append(out, path.Clean(d))
	}
	return out
}

func Volume(host, guest string, ro bool) string {
	v := host + ":" + guest
	if ro {
		v += ":ro"
	}
	return v
}
