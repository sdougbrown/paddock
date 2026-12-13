package pinit

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

func workerGroup() error {
	err := syscall.Setpgid(0, 0)
	if err == syscall.EPERM && syscall.Getpgrp() == os.Getpid() {
		return nil
	}
	return err
}

func signalWorker(pid, uid int, sig syscall.Signal) error {
	status, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !workerUID(string(status), uid) {
		return errors.New("worker uid mismatch")
	}
	if err := syscall.Kill(-pid, sig); err != syscall.ESRCH {
		return err
	}
	return nil
}
