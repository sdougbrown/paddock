package runstage

import (
	"os"
	"os/exec"

	"golang.org/x/sys/unix"
)

// Either supervisor can die while the attached client has the terminal
// in raw mode. Both save the original state before authorizing startup.
func saveLeaseTerminal(cmd *exec.Cmd) func() {
	f, ok := cmd.Stdin.(*os.File)
	if !ok || f == nil {
		return func() {}
	}
	state, err := unix.IoctlGetTermios(int(f.Fd()), unix.TCGETS)
	if err != nil {
		return func() {}
	}
	return func() { _ = unix.IoctlSetTermios(int(f.Fd()), unix.TCSETS, state) }
}
