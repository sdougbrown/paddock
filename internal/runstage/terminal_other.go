//go:build !linux

package runstage

import "os/exec"

// Leased Podman clients only run on Linux.
func saveLeaseTerminal(*exec.Cmd) func() { return func() {} }
