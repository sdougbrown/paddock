package runstage

import (
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"time"

	"github.com/sdougbrown/paddock/internal/config"
	"github.com/sdougbrown/paddock/internal/instance"
)

const ReapCommand = "__paddock_reap_instance"

// SpawnIdleReaper leaves a one-shot timer independent of the worker's session and pipes.
func SpawnIdleReaper(exe, stateRoot, key string, gen uint64, ttl time.Duration) error {
	if exe == "" {
		var err error
		exe, err = os.Executable()
		if err != nil {
			return err
		}
	}
	cmd := exec.Command(exe, ReapCommand, stateRoot, key, strconv.FormatUint(gen, 10), ttl.String())
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}

func DispatchReaper(args []string, stopFn func(instance.Meta) error) (int, bool) {
	if len(args) == 0 || args[0] != ReapCommand {
		return 0, false
	}
	if len(args) != 5 || args[1] == "" || !config.ValidInstanceKey(args[2]) {
		fmt.Fprintln(os.Stderr, "paddock: invalid reaper arguments")
		return 1, true
	}
	gen, genErr := strconv.ParseUint(args[3], 10, 64)
	ttl, err := time.ParseDuration(args[4])
	if genErr != nil || err != nil || ttl <= 0 {
		fmt.Fprintln(os.Stderr, "paddock: invalid reaper generation or TTL")
		return 1, true
	}
	time.Sleep(ttl)
	time.Sleep(50 * time.Millisecond)
	if _, err := (instance.Store{StateRoot: args[1]}).Reap(args[2], gen, stopFn); err != nil {
		fmt.Fprintln(os.Stderr, "paddock: reap instance:", err)
		return 1, true
	}
	return 0, true
}
