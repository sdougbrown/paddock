// Package filelock serializes local cache and trust updates.
package filelock

import (
	"os"
	"syscall"
)

// Acquire holds an exclusive lock until the caller closes the file.
func Acquire(name string) (*os.File, error) {
	return acquire(name, syscall.LOCK_EX)
}

// TryAcquire returns immediately with ok=false if another holder owns the lock.
func TryAcquire(name string) (*os.File, bool, error) {
	f, err := acquire(name, syscall.LOCK_EX|syscall.LOCK_NB)
	if err == syscall.EWOULDBLOCK || err == syscall.EAGAIN {
		return nil, false, nil
	}
	return f, err == nil, err
}

func acquire(name string, op int) (*os.File, error) {
	f, err := os.OpenFile(name, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), op); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}
