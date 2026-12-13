//go:build !linux

package pinit

import (
	"errors"
	"syscall"
)

func workerGroup() error { return errors.New("worker process groups require Linux") }
func signalWorker(int, int, syscall.Signal) error {
	return errors.New("worker signalling requires Linux")
}
