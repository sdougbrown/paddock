package runstage

import (
	"fmt"
	"os"
	"os/exec"
	"testing"

	"github.com/sdougbrown/paddock/internal/engine"
	"golang.org/x/sys/unix"
)

func TestLeasedTerminalAfterKill(t *testing.T) {
	if fault := os.Getenv("PADDOCK_TEST_TTY_KILL"); fault != "" {
		client := exec.Command("/bin/sh", "-c", `stty raw -echo && kill -KILL $$`)
		if fault == "watchdog" {
			client = exec.Command("/bin/sh", "-c", `stty raw -echo && kill -KILL "$PPID"`)
		}
		client.Stdin = os.Stdin
		os.Exit(ServeLeased(func() (engine.RuntimeOwner, error) { return testOwner{}, nil }, client, func() {}, func() error { return nil }, RunDirs{}))
	}
	for _, fault := range []string{"client", "watchdog"} {
		t.Run(fault, func(t *testing.T) {
			master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer master.Close()
			fd := int(master.Fd())
			if err := unix.IoctlSetPointerInt(fd, unix.TIOCSPTLCK, 0); err != nil {
				t.Fatal(err)
			}
			n, err := unix.IoctlGetInt(fd, unix.TIOCGPTN)
			if err != nil {
				t.Fatal(err)
			}
			slave, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", n), os.O_RDWR|unix.O_NOCTTY, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer slave.Close()
			state := func() unix.Termios {
				s, err := unix.IoctlGetTermios(int(slave.Fd()), unix.TCGETS)
				if err != nil {
					t.Fatal(err)
				}
				return *s
			}
			before := state()
			cmd := exec.Command(os.Args[0], "-test.run=^TestLeasedTerminalAfterKill$")
			cmd.Stdin = slave
			cmd.Env = append(os.Environ(), "PADDOCK_TEST_TTY_KILL="+fault, "GORACE=atexit_sleep_ms=0")
			if _, err := RunLeased(t.Context(), cmd, nil); err == nil || state() != before {
				t.Fatalf("expected failed run with restored terminal: %v", err)
			}
		})
	}
}
